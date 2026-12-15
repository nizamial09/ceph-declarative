package rgw

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/ceph/go-ceph/rgw/admin"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/resources"
)

// applyProviderLogged wires a provider with fakes that share one ordered call log.
func applyProviderLogged(fakeAdmin *fakeAdminClient, fakeS3 *fakeS3Creator) (*Provider, *callLog) {
	log := &callLog{}
	fakeAdmin.log = log
	fakeS3.log = log
	return applyProvider(fakeAdmin, fakeS3), log
}

func TestProviderApplyExistingBucketSkipsAllTier1(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	fakeAdmin := &fakeAdminClient{
		getBucket: func(b admin.Bucket) (admin.Bucket, error) {
			return admin.Bucket{Bucket: b.Bucket, Owner: "someone", ID: "id"}, nil // already exists
		},
		getUser: func(string) (admin.User, error) {
			t.Fatal("owner must not be consulted for an existing bucket")
			return admin.User{}, nil
		},
	}
	fakeS3 := &fakeS3Creator{}
	provider, _ := applyProviderLogged(fakeAdmin, fakeS3)

	body := "kind: RGWBucket\nspec:\n  name: locked-data\n  owner: app\n  versioning: Enabled\n  object_lock:\n    enabled: true\n    mode: GOVERNANCE\n    retention_days: 30\n  quota:\n    max_size: 1GiB\n    max_objects: 100\n"
	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	if err := provider.Apply(context.Background(), env, []manifest.RawResource{rgwBucketResource(1, body)}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fakeS3.created) != 0 || len(fakeS3.versioned) != 0 || len(fakeS3.objectLocks) != 0 {
		t.Fatalf("existing bucket must not trigger any S3 config: %+v", fakeS3)
	}
	if len(fakeAdmin.linkedBuckets) != 0 || len(fakeAdmin.quotas) != 0 {
		t.Fatal("existing bucket must not be re-linked or re-quota'd")
	}
	if !strings.Contains(reporter.all(), "reconciled 1 RGW bucket (1 already exists)") {
		t.Fatalf("unexpected summary:\n%s", reporter.all())
	}
}

func TestProviderApplyKeyedOwnerObjectLockAndQuota(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	bucketCalls := 0
	fakeAdmin := &fakeAdminClient{
		getBucket: func(b admin.Bucket) (admin.Bucket, error) {
			bucketCalls++
			if bucketCalls == 1 {
				return admin.Bucket{}, admin.ErrNoSuchBucket // existence check
			}
			return admin.Bucket{Bucket: b.Bucket, Owner: "app"}, nil // quota owner read
		},
		getUser: func(uid string) (admin.User, error) {
			return admin.User{ID: uid, Keys: []admin.UserKeySpec{{AccessKey: "OAK", SecretKey: "OSK"}}}, nil
		},
	}
	fakeS3 := &fakeS3Creator{}
	provider, log := applyProviderLogged(fakeAdmin, fakeS3)

	body := "kind: RGWBucket\nspec:\n  name: locked-data\n  owner: app\n  object_lock:\n    enabled: true\n    mode: GOVERNANCE\n    retention_days: 30\n  quota:\n    max_size: 1GiB\n    max_objects: 1000\n"
	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	if err := provider.Apply(context.Background(), env, []manifest.RawResource{rgwBucketResource(1, body)}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Exact cross-component order (no versioning, no link for a keyed owner).
	wantOrder := []string{"CreateBucket", "PutObjectLockConfiguration", "SetIndividualBucketQuota"}
	if got := log.all(); !reflect.DeepEqual(got, wantOrder) {
		t.Fatalf("call order = %v, want %v", got, wantOrder)
	}
	// CreateBucket enabled Object Lock, with the owner's keys.
	if !fakeS3.created[0].objectLockEnabled || fakeS3.created[0].accessKey != "OAK" {
		t.Fatalf("unexpected CreateBucket: %+v", fakeS3.created[0])
	}
	// Object Lock default retention mapped correctly.
	lock := fakeS3.objectLocks[0].config
	if lock.mode != "GOVERNANCE" || lock.days == nil || *lock.days != 30 || lock.years != nil {
		t.Fatalf("unexpected object lock config: %+v", lock)
	}
	// Quota used the live owner and the parsed byte size.
	q := fakeAdmin.quotas[0]
	if q.UID != "app" || q.Bucket != "locked-data" || q.Enabled == nil || !*q.Enabled {
		t.Fatalf("unexpected quota target: %+v", q)
	}
	if q.MaxSize == nil || *q.MaxSize != 1<<30 || q.MaxObjects == nil || *q.MaxObjects != 1000 {
		t.Fatalf("unexpected quota limits: %+v", q)
	}
}

func TestProviderApplyQuotaUsesAccountIDOwner(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	const accountID = "RGW00000000000000001"
	bucketCalls := 0
	fakeAdmin := &fakeAdminClient{
		getBucket: func(b admin.Bucket) (admin.Bucket, error) {
			bucketCalls++
			if bucketCalls == 1 {
				return admin.Bucket{}, admin.ErrNoSuchBucket
			}
			return admin.Bucket{Bucket: b.Bucket, Owner: accountID}, nil // account-owned bucket
		},
		getUser: func(uid string) (admin.User, error) {
			return admin.User{ID: uid, Keys: []admin.UserKeySpec{{AccessKey: "OAK", SecretKey: "OSK"}}}, nil
		},
	}
	fakeS3 := &fakeS3Creator{}
	provider, _ := applyProviderLogged(fakeAdmin, fakeS3)

	body := "kind: RGWBucket\nspec:\n  name: acct-data\n  owner: acct-user\n  quota:\n    max_objects: 42\n"
	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	if err := provider.Apply(context.Background(), env, []manifest.RawResource{rgwBucketResource(1, body)}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fakeAdmin.quotas) != 1 || fakeAdmin.quotas[0].UID != accountID {
		t.Fatalf("quota must target the live account-id owner, got %+v", fakeAdmin.quotas)
	}
}

func TestProviderApplyKeylessOwnerFullTier1Order(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	bucketCalls := 0
	fakeAdmin := &fakeAdminClient{
		getBucket: func(b admin.Bucket) (admin.Bucket, error) {
			bucketCalls++
			switch bucketCalls {
			case 1:
				return admin.Bucket{}, admin.ErrNoSuchBucket // existence
			case 2:
				return admin.Bucket{Bucket: b.Bucket, ID: "kid"}, nil // link readback
			default:
				return admin.Bucket{Bucket: b.Bucket, Owner: "app"}, nil // quota owner read
			}
		},
		getUser: func(uid string) (admin.User, error) { return admin.User{ID: uid}, nil }, // keyless
	}
	fakeS3 := &fakeS3Creator{}
	provider, log := applyProviderLogged(fakeAdmin, fakeS3)

	// versioning Enabled is redundant under Object Lock and must be skipped.
	body := "kind: RGWBucket\nspec:\n  name: shared-locked\n  owner: app\n  versioning: Enabled\n  object_lock:\n    enabled: true\n    mode: COMPLIANCE\n    retention_years: 3\n  quota:\n    max_size: 10GiB\n"
	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	if err := provider.Apply(context.Background(), env, []manifest.RawResource{rgwBucketResource(1, body)}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantOrder := []string{"CreateBucket", "PutObjectLockConfiguration", "LinkBucket", "SetIndividualBucketQuota"}
	if got := log.all(); !reflect.DeepEqual(got, wantOrder) {
		t.Fatalf("call order = %v, want %v", got, wantOrder)
	}
	if len(fakeS3.versioned) != 0 {
		t.Fatalf("redundant versioning under Object Lock must be skipped, got %+v", fakeS3.versioned)
	}
	// Keyless bucket created and configured with admin creds before ownership transfer.
	if fakeS3.created[0].accessKey != testAccessKey {
		t.Fatalf("keyless bucket must use admin creds, got %q", fakeS3.created[0].accessKey)
	}
	if fakeAdmin.linkedBuckets[0].UID != "app" || fakeAdmin.linkedBuckets[0].BucketID != "kid" {
		t.Fatalf("unexpected link: %+v", fakeAdmin.linkedBuckets[0])
	}
	lock := fakeS3.objectLocks[0].config
	if lock.mode != "COMPLIANCE" || lock.years == nil || *lock.years != 3 || lock.days != nil {
		t.Fatalf("unexpected object lock config: %+v", lock)
	}
	if fakeAdmin.quotas[0].MaxSize == nil || *fakeAdmin.quotas[0].MaxSize != 10*(1<<30) {
		t.Fatalf("unexpected quota size: %+v", fakeAdmin.quotas[0])
	}
}

func TestProviderApplyStandaloneVersioning(t *testing.T) {
	for _, status := range []string{"Enabled", "Suspended"} {
		t.Run(status, func(t *testing.T) {
			commander := bootstrapAndDiscoveryCommander()
			reporter := &recordingReporter{}

			fakeAdmin := &fakeAdminClient{
				getBucket: func(admin.Bucket) (admin.Bucket, error) { return admin.Bucket{}, admin.ErrNoSuchBucket },
				getUser: func(uid string) (admin.User, error) {
					return admin.User{ID: uid, Keys: []admin.UserKeySpec{{AccessKey: "OAK", SecretKey: "OSK"}}}, nil
				},
			}
			fakeS3 := &fakeS3Creator{}
			provider, log := applyProviderLogged(fakeAdmin, fakeS3)

			body := "kind: RGWBucket\nspec:\n  name: ver-data\n  owner: app\n  versioning: " + status + "\n"
			env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
			if err := provider.Apply(context.Background(), env, []manifest.RawResource{rgwBucketResource(1, body)}); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			wantOrder := []string{"CreateBucket", "PutBucketVersioning"}
			if got := log.all(); !reflect.DeepEqual(got, wantOrder) {
				t.Fatalf("call order = %v, want %v", got, wantOrder)
			}
			if len(fakeS3.versioned) != 1 || fakeS3.versioned[0].status != status {
				t.Fatalf("unexpected versioning calls: %+v", fakeS3.versioned)
			}
			if fakeS3.created[0].objectLockEnabled {
				t.Fatal("object lock must not be enabled for a plain versioning bucket")
			}
		})
	}
}
