package rgw

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/nizamial09/ceph-declarative/internal/clients"
)

// s3Region is a placeholder region required by the AWS SDK's signing machinery. RGW ignores the
// value for request routing (the endpoint is fixed and path-style), but the SDK must be given a
// non-empty region to sign requests.
const s3Region = "us-east-1"

// objectLockConfig is the resolved default Object Lock retention rule applied after bucket creation.
// Exactly one of days/years is non-nil (enforced in Validate); mode is "GOVERNANCE" or "COMPLIANCE".
type objectLockConfig struct {
	mode  string
	days  *int32
	years *int32
}

// rgwS3BucketCreator performs the S3 data-path operations bucket reconciliation needs over the RGW
// S3 endpoint. It is a narrow, mockable seam so reconciliation is unit-tested fully offline. A single
// creator (bound to one key pair) is reused for all post-create configuration of a bucket, so a
// keyless owner's bucket is configured before ownership is transferred.
type rgwS3BucketCreator interface {
	// CreateBucket issues an S3 PutBucket. locationConstraint, when non-empty, is sent as the
	// CreateBucketConfiguration LocationConstraint; empty omits the configuration (default
	// placement). objectLockEnabled sets ObjectLockEnabledForBucket (which also enables versioning).
	CreateBucket(ctx context.Context, name, locationConstraint string, objectLockEnabled bool) error
	// PutBucketVersioning sets the bucket's versioning state ("Enabled" or "Suspended").
	PutBucketVersioning(ctx context.Context, name, status string) error
	// PutObjectLockConfiguration applies a default Object Lock retention rule to the bucket.
	PutObjectLockConfiguration(ctx context.Context, name string, config objectLockConfig) error
}

// s3CreatorFactory builds an rgwS3BucketCreator bound to an endpoint and a single key pair. It is a
// field on Provider so tests inject a fake without a live RGW; access/secret keys are passed by
// value and never logged.
type s3CreatorFactory func(endpoint, accessKey, secretKey string, httpClient *http.Client) rgwS3BucketCreator

// s3Creator is the real rgwS3BucketCreator backed by the AWS SDK v2 S3 client pointed at RGW.
type s3Creator struct {
	client *s3.Client
}

// defaultS3CreatorFactory builds a path-style S3 client with static credentials and the same
// TLS-configured HTTP client discovered for the Admin Ops endpoint.
func defaultS3CreatorFactory(endpoint, accessKey, secretKey string, httpClient *http.Client) rgwS3BucketCreator {
	client := s3.New(s3.Options{
		Region:       s3Region,
		Credentials:  credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
		BaseEndpoint: aws.String(endpoint),
		UsePathStyle: true,
		HTTPClient:   httpClient,
	})
	return &s3Creator{client: client}
}

// CreateBucket issues an S3 PutBucket against RGW. When locationConstraint is set it is sent as the
// CreateBucketConfiguration LocationConstraint (RGW parses "<zonegroup_api_name>:<placement>");
// otherwise the configuration is omitted so RGW uses the default placement. objectLockEnabled sets
// ObjectLockEnabledForBucket on the request.
func (c *s3Creator) CreateBucket(ctx context.Context, name, locationConstraint string, objectLockEnabled bool) error {
	input := &s3.CreateBucketInput{Bucket: aws.String(name)}
	if locationConstraint != "" {
		input.CreateBucketConfiguration = &s3types.CreateBucketConfiguration{
			LocationConstraint: s3types.BucketLocationConstraint(locationConstraint),
		}
	}
	if objectLockEnabled {
		input.ObjectLockEnabledForBucket = aws.Bool(true)
	}
	if _, err := c.client.CreateBucket(ctx, input); err != nil {
		return err
	}
	return nil
}

// PutBucketVersioning sets the bucket's versioning state.
func (c *s3Creator) PutBucketVersioning(ctx context.Context, name, status string) error {
	_, err := c.client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket: aws.String(name),
		VersioningConfiguration: &s3types.VersioningConfiguration{
			Status: s3types.BucketVersioningStatus(status),
		},
	})
	return err
}

// PutObjectLockConfiguration applies a default Object Lock retention rule to the bucket. Exactly one
// of config.days / config.years is non-nil.
func (c *s3Creator) PutObjectLockConfiguration(ctx context.Context, name string, config objectLockConfig) error {
	retention := &s3types.DefaultRetention{Mode: objectLockRetentionMode(config.mode)}
	if config.days != nil {
		retention.Days = config.days
	}
	if config.years != nil {
		retention.Years = config.years
	}
	_, err := c.client.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{
		Bucket: aws.String(name),
		ObjectLockConfiguration: &s3types.ObjectLockConfiguration{
			ObjectLockEnabled: s3types.ObjectLockEnabledEnabled,
			Rule:              &s3types.ObjectLockRule{DefaultRetention: retention},
		},
	})
	return err
}

// objectLockRetentionMode maps the manifest mode string to the S3 enum.
func objectLockRetentionMode(mode string) s3types.ObjectLockRetentionMode {
	if mode == "GOVERNANCE" {
		return s3types.ObjectLockRetentionModeGovernance
	}
	return s3types.ObjectLockRetentionModeCompliance
}

// bucketLocationConstraint composes the RGW LocationConstraint for a placement target. RGW expects
// "<zonegroup_api_name>:<placement_target>"; when the zonegroup api name could not be discovered it
// falls back to the bare placement target (RGW resolves it against the current zonegroup). An empty
// placement target yields an empty constraint (default placement).
func bucketLocationConstraint(zonegroupAPIName, placementTarget string) string {
	if placementTarget == "" {
		return ""
	}
	if zonegroupAPIName == "" {
		return placementTarget
	}
	return zonegroupAPIName + ":" + placementTarget
}

// zonegroupResolver discovers the active zonegroup's API name, best-effort. It returns "" when the
// name cannot be determined, in which case placement constraints fall back to the bare target.
type zonegroupResolver func(ctx context.Context, runner clients.CommandRunner) string

// defaultZonegroupAPIName best-effort reads the active zonegroup's api_name via
// `radosgw-admin zonegroup get`. Any failure (tool unavailable, parse error) yields "" so apply is
// never blocked by placement discovery.
func defaultZonegroupAPIName(ctx context.Context, runner clients.CommandRunner) string {
	if runner == nil {
		return ""
	}
	output, err := runner.RunCephTool(ctx, "radosgw-admin", "zonegroup", "get", "--format", "json")
	if err != nil {
		return ""
	}
	var parsed struct {
		APIName string `json:"api_name"`
	}
	if err := json.Unmarshal(output, &parsed); err != nil {
		return ""
	}
	return parsed.APIName
}
