package rgw

import (
	"context"
	"strings"
	"testing"

	"github.com/ceph/go-ceph/rgw/admin"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/resources"
)

func rgwBucketResource(docIndex int, body string) manifest.RawResource {
	return manifest.RawResource{Kind: BucketKind, DocIndex: docIndex, RawYAML: []byte(body)}
}

func TestBucketLocationConstraint(t *testing.T) {
	cases := []struct {
		zonegroup string
		placement string
		want      string
	}{
		{"", "", ""},                        // no placement -> no constraint
		{"default", "", ""},                 // no placement wins even with a zonegroup
		{"", "fast", "fast"},                // unknown zonegroup -> bare target
		{"default", "fast", "default:fast"}, // composed form
	}
	for _, tc := range cases {
		if got := bucketLocationConstraint(tc.zonegroup, tc.placement); got != tc.want {
			t.Fatalf("bucketLocationConstraint(%q,%q)=%q want %q", tc.zonegroup, tc.placement, got, tc.want)
		}
	}
}

func TestIsBucketNotFound(t *testing.T) {
	if !isBucketNotFound(admin.ErrNoSuchBucket) {
		t.Fatal("ErrNoSuchBucket should classify as not-found")
	}
	if !isBucketNotFound(admin.ErrNoSuchKey) {
		t.Fatal("ErrNoSuchKey should classify as not-found (some RGW versions)")
	}
	if isBucketNotFound(admin.ErrAccessDenied) {
		t.Fatal("AccessDenied must not be treated as not-found")
	}
	if isBucketNotFound(nil) {
		t.Fatal("nil must not be not-found")
	}
}

func TestTenantQualifiedUID(t *testing.T) {
	if got := tenantQualifiedUID("app", ""); got != "app" {
		t.Fatalf("untenanted uid: got %q", got)
	}
	if got := tenantQualifiedUID("app", "acme"); got != "acme$app" {
		t.Fatalf("tenanted uid: got %q", got)
	}
}

func TestProviderValidateBuckets(t *testing.T) {
	provider := New()

	cases := []struct {
		name       string
		resources  []manifest.RawResource
		wantErr    bool
		errSubstrs []string
	}{
		{
			name:      "valid minimal",
			resources: []manifest.RawResource{rgwBucketResource(1, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n")},
		},
		{
			name:      "valid with dots and placement",
			resources: []manifest.RawResource{rgwBucketResource(1, "kind: RGWBucket\nspec:\n  name: a.b.c\n  owner: app\n  placement_target: fast\n")},
		},
		{
			name:       "uppercase name rejected",
			resources:  []manifest.RawResource{rgwBucketResource(2, "kind: RGWBucket\nspec:\n  name: AppData\n  owner: app\n")},
			wantErr:    true,
			errSubstrs: []string{"document 2", "spec.name"},
		},
		{
			name:       "too short name rejected",
			resources:  []manifest.RawResource{rgwBucketResource(3, "kind: RGWBucket\nspec:\n  name: ab\n  owner: app\n")},
			wantErr:    true,
			errSubstrs: []string{"document 3", "3-63"},
		},
		{
			name:       "too long name rejected",
			resources:  []manifest.RawResource{rgwBucketResource(4, "kind: RGWBucket\nspec:\n  name: "+strings.Repeat("a", 64)+"\n  owner: app\n")},
			wantErr:    true,
			errSubstrs: []string{"document 4", "3-63"},
		},
		{
			name:       "consecutive dots rejected",
			resources:  []manifest.RawResource{rgwBucketResource(5, "kind: RGWBucket\nspec:\n  name: a..b\n  owner: app\n")},
			wantErr:    true,
			errSubstrs: []string{"document 5", "consecutive dots"},
		},
		{
			name:       "ipv4 name rejected",
			resources:  []manifest.RawResource{rgwBucketResource(6, "kind: RGWBucket\nspec:\n  name: 192.168.1.1\n  owner: app\n")},
			wantErr:    true,
			errSubstrs: []string{"document 6", "IPv4"},
		},
		{
			name:       "leading hyphen rejected",
			resources:  []manifest.RawResource{rgwBucketResource(7, "kind: RGWBucket\nspec:\n  name: -abc\n  owner: app\n")},
			wantErr:    true,
			errSubstrs: []string{"document 7", "spec.name"},
		},
		{
			name:       "trailing hyphen rejected",
			resources:  []manifest.RawResource{rgwBucketResource(8, "kind: RGWBucket\nspec:\n  name: abc-\n  owner: app\n")},
			wantErr:    true,
			errSubstrs: []string{"document 8", "spec.name"},
		},
		{
			name:       "missing owner rejected",
			resources:  []manifest.RawResource{rgwBucketResource(9, "kind: RGWBucket\nspec:\n  name: app-data\n")},
			wantErr:    true,
			errSubstrs: []string{"document 9", "spec.owner"},
		},
		{
			name:       "unknown field rejected",
			resources:  []manifest.RawResource{rgwBucketResource(10, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n  bogus: 1\n")},
			wantErr:    true,
			errSubstrs: []string{"document 10"},
		},
		{
			name: "duplicate name/tenant/service rejected",
			resources: []manifest.RawResource{
				rgwBucketResource(1, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n"),
				rgwBucketResource(2, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n"),
			},
			wantErr:    true,
			errSubstrs: []string{"document 2", "duplicate", "document 1"},
		},
		{
			name: "same name different service allowed",
			resources: []manifest.RawResource{
				rgwBucketResource(1, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n  service_id: east\n"),
				rgwBucketResource(2, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n  service_id: west\n"),
			},
		},
		{
			name: "cross-resource tenant mismatch rejected",
			resources: []manifest.RawResource{
				rgwAccountUserResource(1, "kind: RGWAccountUser\nspec:\n  uid: app\n  display_name: app\n  account_id: RGW00000000000000001\n  tenant: t1\n"),
				rgwBucketResource(2, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n  tenant: t2\n"),
			},
			wantErr:    true,
			errSubstrs: []string{"document 2", "tenant"},
		},
		{
			name: "cross-resource service_id mismatch rejected",
			resources: []manifest.RawResource{
				rgwUserResource(1, "kind: RGWUser\nspec:\n  uid: app\n  display_name: App\n  service_id: east\n"),
				rgwBucketResource(2, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n  service_id: west\n"),
			},
			wantErr:    true,
			errSubstrs: []string{"document 2", "service_id"},
		},
		{
			name: "cross-resource max_buckets exceeded rejected",
			resources: []manifest.RawResource{
				rgwUserResource(1, "kind: RGWUser\nspec:\n  uid: app\n  display_name: App\n  max_buckets: 1\n"),
				rgwBucketResource(2, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n"),
				rgwBucketResource(3, "kind: RGWBucket\nspec:\n  name: app-logs\n  owner: app\n"),
			},
			wantErr:    true,
			errSubstrs: []string{"max_buckets", "app"},
		},
		{
			name: "cross-resource max_buckets within limit allowed",
			resources: []manifest.RawResource{
				rgwUserResource(1, "kind: RGWUser\nspec:\n  uid: app\n  display_name: App\n  max_buckets: 2\n"),
				rgwBucketResource(2, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n"),
				rgwBucketResource(3, "kind: RGWBucket\nspec:\n  name: app-logs\n  owner: app\n"),
			},
		},
		{
			name: "unlimited max_buckets allowed",
			resources: []manifest.RawResource{
				rgwUserResource(1, "kind: RGWUser\nspec:\n  uid: app\n  display_name: App\n  max_buckets: -1\n"),
				rgwBucketResource(2, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n"),
				rgwBucketResource(3, "kind: RGWBucket\nspec:\n  name: app-logs\n  owner: app\n"),
			},
		},
		{
			name:      "external pre-existing owner allowed",
			resources: []manifest.RawResource{rgwBucketResource(1, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: not-in-manifest\n")},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := provider.Validate(tc.resources, nil)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				for _, want := range tc.errSubstrs {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error %q missing %q", err.Error(), want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestProviderValidateBucketTier1Options(t *testing.T) {
	provider := New()

	cases := []struct {
		name       string
		body       string
		wantErr    bool
		errSubstrs []string
	}{
		{
			name: "object lock enabled only",
			body: "kind: RGWBucket\nspec:\n  name: locked-data\n  owner: app\n  object_lock:\n    enabled: true\n",
		},
		{
			name: "object lock governance days",
			body: "kind: RGWBucket\nspec:\n  name: locked-data\n  owner: app\n  object_lock:\n    enabled: true\n    mode: GOVERNANCE\n    retention_days: 30\n",
		},
		{
			name: "object lock compliance years",
			body: "kind: RGWBucket\nspec:\n  name: locked-data\n  owner: app\n  object_lock:\n    enabled: true\n    mode: COMPLIANCE\n    retention_years: 2\n",
		},
		{
			name: "versioning enabled",
			body: "kind: RGWBucket\nspec:\n  name: ver-data\n  owner: app\n  versioning: Enabled\n",
		},
		{
			name: "versioning suspended",
			body: "kind: RGWBucket\nspec:\n  name: ver-data\n  owner: app\n  versioning: Suspended\n",
		},
		{
			name: "quota size string",
			body: "kind: RGWBucket\nspec:\n  name: q-data\n  owner: app\n  quota:\n    max_size: 500GiB\n",
		},
		{
			name: "quota objects",
			body: "kind: RGWBucket\nspec:\n  name: q-data\n  owner: app\n  quota:\n    max_objects: 1000000\n",
		},
		{
			name: "quota unlimited both",
			body: "kind: RGWBucket\nspec:\n  name: q-data\n  owner: app\n  quota:\n    max_size: -1\n    max_objects: -1\n",
		},
		{
			name:       "invalid versioning value",
			body:       "kind: RGWBucket\nspec:\n  name: ver-data\n  owner: app\n  versioning: On\n",
			wantErr:    true,
			errSubstrs: []string{"spec.versioning"},
		},
		{
			name:       "suspended versioning with object lock",
			body:       "kind: RGWBucket\nspec:\n  name: locked-data\n  owner: app\n  versioning: Suspended\n  object_lock:\n    enabled: true\n",
			wantErr:    true,
			errSubstrs: []string{"versioning", "object_lock"},
		},
		{
			name:       "both retention periods",
			body:       "kind: RGWBucket\nspec:\n  name: locked-data\n  owner: app\n  object_lock:\n    enabled: true\n    mode: GOVERNANCE\n    retention_days: 30\n    retention_years: 1\n",
			wantErr:    true,
			errSubstrs: []string{"retention_days", "retention_years"},
		},
		{
			name:       "mode without enabled",
			body:       "kind: RGWBucket\nspec:\n  name: locked-data\n  owner: app\n  object_lock:\n    enabled: false\n    mode: GOVERNANCE\n    retention_days: 30\n",
			wantErr:    true,
			errSubstrs: []string{"enabled is false"},
		},
		{
			name:       "retention without mode",
			body:       "kind: RGWBucket\nspec:\n  name: locked-data\n  owner: app\n  object_lock:\n    enabled: true\n    retention_days: 30\n",
			wantErr:    true,
			errSubstrs: []string{"retention without a mode"},
		},
		{
			name:       "mode without retention",
			body:       "kind: RGWBucket\nspec:\n  name: locked-data\n  owner: app\n  object_lock:\n    enabled: true\n    mode: GOVERNANCE\n",
			wantErr:    true,
			errSubstrs: []string{"requires one of retention_days or retention_years"},
		},
		{
			name:       "invalid mode value",
			body:       "kind: RGWBucket\nspec:\n  name: locked-data\n  owner: app\n  object_lock:\n    enabled: true\n    mode: STRICT\n    retention_days: 30\n",
			wantErr:    true,
			errSubstrs: []string{"object_lock.mode"},
		},
		{
			name:       "zero retention days",
			body:       "kind: RGWBucket\nspec:\n  name: locked-data\n  owner: app\n  object_lock:\n    enabled: true\n    mode: GOVERNANCE\n    retention_days: 0\n",
			wantErr:    true,
			errSubstrs: []string{"retention_days"},
		},
		{
			name:       "empty quota block",
			body:       "kind: RGWBucket\nspec:\n  name: q-data\n  owner: app\n  quota: {}\n",
			wantErr:    true,
			errSubstrs: []string{"at least one of max_size or max_objects"},
		},
		{
			name:       "invalid max_size unit",
			body:       "kind: RGWBucket\nspec:\n  name: q-data\n  owner: app\n  quota:\n    max_size: 5XB\n",
			wantErr:    true,
			errSubstrs: []string{"quota.max_size"},
		},
		{
			name:       "max_objects below -1",
			body:       "kind: RGWBucket\nspec:\n  name: q-data\n  owner: app\n  quota:\n    max_objects: -2\n",
			wantErr:    true,
			errSubstrs: []string{"quota.max_objects"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := provider.Validate([]manifest.RawResource{rgwBucketResource(1, tc.body)}, nil)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				for _, want := range tc.errSubstrs {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error %q missing %q", err.Error(), want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// applyProvider wires a provider with fake admin + S3 clients for Apply tests.
func applyProvider(fakeAdmin *fakeAdminClient, fakeS3 *fakeS3Creator) *Provider {
	provider := New()
	provider.newAdminClient = func(string, adminCredentials, admin.HTTPClient) (rgwAdminClient, error) {
		return fakeAdmin, nil
	}
	provider.newS3Creator = fakeS3.factory()
	return provider
}

func TestProviderApplyBucketAfterOwnerEvenIfDeclaredAbove(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	fakeAdmin := &fakeAdminClient{}
	// The owner exists only once reconcileUser has created it; this proves buckets run after users
	// even though the bucket is declared first in the manifest.
	fakeAdmin.getUser = func(uid string) (admin.User, error) {
		for _, created := range fakeAdmin.created {
			if created.ID == uid {
				return admin.User{ID: uid, Keys: []admin.UserKeySpec{{AccessKey: "OWNERAK", SecretKey: "OWNERSK"}}}, nil
			}
		}
		return admin.User{}, admin.ErrNoSuchUser
	}

	fakeS3 := &fakeS3Creator{}
	provider := applyProvider(fakeAdmin, fakeS3)

	// Bucket declared BEFORE its owner user.
	resourcesIn := []manifest.RawResource{
		rgwBucketResource(1, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n"),
		rgwUserResource(2, "kind: RGWUser\nspec:\n  uid: app\n  display_name: App\n"),
	}

	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	if err := provider.Apply(context.Background(), env, resourcesIn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fakeAdmin.created) != 1 || fakeAdmin.created[0].ID != "app" {
		t.Fatalf("expected the owner user to be created, got %+v", fakeAdmin.created)
	}
	if len(fakeS3.created) != 1 || fakeS3.created[0].name != "app-data" {
		t.Fatalf("expected one bucket 'app-data' created, got %+v", fakeS3.created)
	}
	// The keyed-owner path uses the owner's S3 keys, not the admin's.
	if fakeS3.created[0].accessKey != "OWNERAK" {
		t.Fatalf("expected bucket created with owner key, got %q", fakeS3.created[0].accessKey)
	}
	if len(fakeAdmin.linkedBuckets) != 0 {
		t.Fatal("keyed owner must not require a LinkBucket call")
	}
	if !strings.Contains(reporter.all(), "reconciled 1 RGW user (1 created), 1 RGW bucket (1 created)") {
		t.Fatalf("unexpected summary:\n%s", reporter.all())
	}
}

func TestProviderApplyExistingBucketLeftUntouched(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	fakeAdmin := &fakeAdminClient{
		getBucket: func(b admin.Bucket) (admin.Bucket, error) {
			return admin.Bucket{Bucket: b.Bucket, Owner: "someone-else", ID: "existing-id"}, nil
		},
		getUser: func(string) (admin.User, error) {
			t.Fatal("owner must not be consulted for an existing bucket")
			return admin.User{}, nil
		},
	}
	fakeS3 := &fakeS3Creator{}
	provider := applyProvider(fakeAdmin, fakeS3)

	// Owner/tenant intentionally differ from the live bucket; nothing must be modified.
	resourcesIn := []manifest.RawResource{
		rgwBucketResource(1, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n"),
	}
	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	if err := provider.Apply(context.Background(), env, resourcesIn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fakeS3.created) != 0 {
		t.Fatalf("existing bucket must not be re-created, got %+v", fakeS3.created)
	}
	if len(fakeAdmin.linkedBuckets) != 0 {
		t.Fatal("existing bucket must not be re-linked")
	}
	if !strings.Contains(reporter.all(), "reconciled 1 RGW bucket (1 already exists)") {
		t.Fatalf("unexpected summary:\n%s", reporter.all())
	}
}

func TestProviderApplyBucketKeylessOwnerLinksOwnership(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	bucketCalls := 0
	fakeAdmin := &fakeAdminClient{
		getBucket: func(b admin.Bucket) (admin.Bucket, error) {
			bucketCalls++
			if bucketCalls == 1 {
				return admin.Bucket{}, admin.ErrNoSuchBucket // existence check: absent
			}
			return admin.Bucket{Bucket: b.Bucket, ID: "new-bkt-id"}, nil // readback for linking
		},
		getUser: func(uid string) (admin.User, error) {
			return admin.User{ID: uid}, nil // keyless owner (no Keys)
		},
	}
	fakeS3 := &fakeS3Creator{}
	provider := applyProvider(fakeAdmin, fakeS3)

	resourcesIn := []manifest.RawResource{
		rgwBucketResource(1, "kind: RGWBucket\nspec:\n  name: shared-data\n  owner: app\n"),
	}
	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	if err := provider.Apply(context.Background(), env, resourcesIn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fakeS3.created) != 1 || fakeS3.created[0].name != "shared-data" {
		t.Fatalf("expected one bucket created, got %+v", fakeS3.created)
	}
	// Keyless owner: the bucket is created with the cephdecl-admin credentials.
	if fakeS3.created[0].accessKey != testAccessKey || fakeS3.created[0].secretKey != testSecretKey {
		t.Fatalf("keyless owner bucket should be created with admin creds, got access=%q", fakeS3.created[0].accessKey)
	}
	if len(fakeAdmin.linkedBuckets) != 1 {
		t.Fatalf("expected exactly one LinkBucket, got %d", len(fakeAdmin.linkedBuckets))
	}
	link := fakeAdmin.linkedBuckets[0]
	if link.UID != "app" || link.BucketID != "new-bkt-id" || link.Bucket != "shared-data" {
		t.Fatalf("unexpected link input: %+v", link)
	}
}

func TestProviderApplyBucketKeylessTenantedOwnerLinksWithTenant(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	bucketCalls := 0
	fakeAdmin := &fakeAdminClient{
		getBucket: func(b admin.Bucket) (admin.Bucket, error) {
			bucketCalls++
			if bucketCalls == 1 {
				return admin.Bucket{}, admin.ErrNoSuchBucket
			}
			return admin.Bucket{Bucket: b.Bucket, ID: "tid"}, nil
		},
		getUser: func(uid string) (admin.User, error) { return admin.User{ID: uid}, nil },
	}
	fakeS3 := &fakeS3Creator{}
	provider := applyProvider(fakeAdmin, fakeS3)

	resourcesIn := []manifest.RawResource{
		rgwBucketResource(1, "kind: RGWBucket\nspec:\n  name: team-data\n  owner: app\n  tenant: acme\n"),
	}
	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	if err := provider.Apply(context.Background(), env, resourcesIn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fakeAdmin.linkedBuckets) != 1 || fakeAdmin.linkedBuckets[0].UID != "acme$app" {
		t.Fatalf("expected tenant-qualified link UID acme$app, got %+v", fakeAdmin.linkedBuckets)
	}
	// The existence check addresses the tenant-qualified bucket reference.
	if fakeAdmin.bucketGets[0] != "acme/team-data" {
		t.Fatalf("expected existence check on acme/team-data, got %q", fakeAdmin.bucketGets[0])
	}
}

func TestProviderApplyBucketMissingOwnerFails(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	fakeAdmin := &fakeAdminClient{
		getBucket: func(admin.Bucket) (admin.Bucket, error) { return admin.Bucket{}, admin.ErrNoSuchBucket },
		getUser:   func(string) (admin.User, error) { return admin.User{}, admin.ErrNoSuchUser },
	}
	fakeS3 := &fakeS3Creator{}
	provider := applyProvider(fakeAdmin, fakeS3)

	resourcesIn := []manifest.RawResource{
		rgwBucketResource(1, "kind: RGWBucket\nspec:\n  name: orphan-data\n  owner: ghost\n"),
	}
	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	err := provider.Apply(context.Background(), env, resourcesIn)
	if err == nil || !strings.Contains(err.Error(), "owner \"ghost\"") {
		t.Fatalf("expected missing-owner error, got %v", err)
	}
	if len(fakeS3.created) != 0 {
		t.Fatal("no bucket should be created when the owner is missing")
	}
}

func TestProviderApplyBucketNoSecretLeak(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	const ownerAK = "OWNERAKLEAKCHECK"
	const ownerSK = "OWNERSKLEAKCHECK"
	fakeAdmin := &fakeAdminClient{
		getBucket: func(admin.Bucket) (admin.Bucket, error) { return admin.Bucket{}, admin.ErrNoSuchBucket },
		getUser: func(uid string) (admin.User, error) {
			return admin.User{ID: uid, Keys: []admin.UserKeySpec{{AccessKey: ownerAK, SecretKey: ownerSK}}}, nil
		},
	}
	fakeS3 := &fakeS3Creator{}
	provider := applyProvider(fakeAdmin, fakeS3)

	resourcesIn := []manifest.RawResource{
		rgwBucketResource(1, "kind: RGWBucket\nspec:\n  name: app-data\n  owner: app\n"),
	}
	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	if err := provider.Apply(context.Background(), env, resourcesIn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	output := reporter.all()
	for _, secret := range []string{ownerAK, ownerSK, testAccessKey, testSecretKey} {
		if strings.Contains(output, secret) {
			t.Fatalf("reporter output leaked key material %q:\n%s", secret, output)
		}
	}
}
