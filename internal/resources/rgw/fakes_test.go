package rgw

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/ceph/go-ceph/rgw/admin"

	"github.com/nizamial09/ceph-declarative/internal/ui"
)

// fakeCommander is a configurable clusterCommander for provider tests. Behavior is supplied
// via function fields; unset fields return benign empty results.
type fakeCommander struct {
	monFunc      func(command map[string]any) ([]byte, error)
	mgrFunc      func(command map[string]any) ([]byte, error)
	daemonsJSON  []byte
	daemonsErr   error
	hostsJSON    []byte
	hostsErr     error
	servicesJSON []byte
	servicesErr  error
}

func (f *fakeCommander) MonCommandJSON(command map[string]any) ([]byte, error) {
	if f.monFunc != nil {
		return f.monFunc(command)
	}
	return []byte("{}"), nil
}

func (f *fakeCommander) MgrCommandJSON(command map[string]any) ([]byte, error) {
	if f.mgrFunc != nil {
		return f.mgrFunc(command)
	}
	return []byte("{}"), nil
}

func (f *fakeCommander) ListOrchestratorDaemons(string) ([]byte, error) {
	if f.daemonsJSON == nil && f.daemonsErr == nil {
		return []byte("[]"), nil
	}
	return f.daemonsJSON, f.daemonsErr
}

func (f *fakeCommander) ListOrchestratorHosts() ([]byte, error) {
	if f.hostsJSON == nil && f.hostsErr == nil {
		return []byte("[]"), nil
	}
	return f.hostsJSON, f.hostsErr
}

func (f *fakeCommander) ListOrchestratorServices(string) ([]byte, error) {
	if f.servicesJSON == nil && f.servicesErr == nil {
		return []byte("[]"), nil
	}
	return f.servicesJSON, f.servicesErr
}

// The remaining clients.ClusterClient methods are unused by the RGW provider but required so a
// fakeCommander can be assigned to resources.Env.ClusterClient and then type-asserted to the
// narrow clusterCommander interface.
func (f *fakeCommander) Close()                                        {}
func (f *fakeCommander) ClusterFSID() (string, error)                  { return "", nil }
func (f *fakeCommander) ApplyOrchestratorSpecs([]byte) (string, error) { return "", nil }
func (f *fakeCommander) ClusterStatusJSON() ([]byte, error)            { return []byte("{}"), nil }
func (f *fakeCommander) SetConfigKey(string, []byte) error             { return nil }
func (f *fakeCommander) GetConfigKey(string) ([]byte, bool, error)     { return nil, false, nil }

// plainClusterClient implements clients.ClusterClient WITHOUT the raw command passthroughs, to
// exercise the provider's "requires raw mgr/mon commands" guard.
type plainClusterClient struct{}

func (plainClusterClient) Close()                                          {}
func (plainClusterClient) ClusterFSID() (string, error)                    { return "", nil }
func (plainClusterClient) ApplyOrchestratorSpecs([]byte) (string, error)   { return "", nil }
func (plainClusterClient) ListOrchestratorServices(string) ([]byte, error) { return []byte("[]"), nil }
func (plainClusterClient) ListOrchestratorDaemons(string) ([]byte, error)  { return []byte("[]"), nil }
func (plainClusterClient) ListOrchestratorHosts() ([]byte, error)          { return []byte("[]"), nil }
func (plainClusterClient) ClusterStatusJSON() ([]byte, error)              { return []byte("{}"), nil }
func (plainClusterClient) SetConfigKey(string, []byte) error               { return nil }
func (plainClusterClient) GetConfigKey(string) ([]byte, bool, error)       { return nil, false, nil }

// fakeRunner is a configurable clients.CommandRunner. Only RunCephTool is used by the provider.
type fakeRunner struct {
	runCephTool func(ctx context.Context, tool string, args ...string) ([]byte, error)
}

func (f *fakeRunner) RunHostCommand(context.Context, string, ...string) ([]byte, error) {
	return nil, fmt.Errorf("RunHostCommand not expected")
}

func (f *fakeRunner) RunHostCommandStreaming(context.Context, io.Writer, io.Writer, string, ...string) error {
	return fmt.Errorf("RunHostCommandStreaming not expected")
}

func (f *fakeRunner) RunCephTool(ctx context.Context, tool string, args ...string) ([]byte, error) {
	if f.runCephTool != nil {
		return f.runCephTool(ctx, tool, args...)
	}
	return nil, fmt.Errorf("RunCephTool not configured")
}

// callLog records an ordered, cross-component sequence of reconciliation calls so tests can assert
// the exact order of S3 and Admin Ops operations.
type callLog struct {
	mu     sync.Mutex
	events []string
}

func (l *callLog) add(event string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *callLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// fakeAdminClient is a configurable rgwAdminClient recording calls so reconciliation can be
// asserted without a live RGW.
type fakeAdminClient struct {
	getUser          func(uid string) (admin.User, error)
	getAccount       func(accountID string) (admin.Account, error)
	getBucket        func(bucket admin.Bucket) (admin.Bucket, error)
	createErr        error
	createAccountErr error
	linkErr          error
	quotaErr         error
	created          []admin.User
	getCalls         int
	accountGets      []string
	createdAccounts  []admin.Account
	bucketGets       []string
	linkedBuckets    []admin.BucketLinkInput
	quotas           []admin.QuotaSpec
	log              *callLog
}

func (f *fakeAdminClient) GetUser(_ context.Context, user admin.User) (admin.User, error) {
	f.getCalls++
	if f.getUser != nil {
		return f.getUser(user.ID)
	}
	return admin.User{}, admin.ErrNoSuchUser
}

func (f *fakeAdminClient) GetAccount(_ context.Context, accountID string) (admin.Account, error) {
	f.accountGets = append(f.accountGets, accountID)
	if f.getAccount != nil {
		return f.getAccount(accountID)
	}
	return admin.Account{ID: accountID}, nil
}

func (f *fakeAdminClient) CreateAccount(_ context.Context, account admin.Account) (admin.Account, error) {
	if f.createAccountErr != nil {
		return admin.Account{}, f.createAccountErr
	}
	f.createdAccounts = append(f.createdAccounts, account)
	return account, nil
}

func (f *fakeAdminClient) CreateUser(_ context.Context, user admin.User) (admin.User, error) {
	if f.createErr != nil {
		return admin.User{}, f.createErr
	}
	f.created = append(f.created, user)
	return user, nil
}

func (f *fakeAdminClient) GetBucketInfo(_ context.Context, bucket admin.Bucket) (admin.Bucket, error) {
	f.bucketGets = append(f.bucketGets, bucket.Bucket)
	if f.getBucket != nil {
		return f.getBucket(bucket)
	}
	return admin.Bucket{}, admin.ErrNoSuchBucket
}

func (f *fakeAdminClient) LinkBucket(_ context.Context, input admin.BucketLinkInput) error {
	if f.linkErr != nil {
		return f.linkErr
	}
	f.log.add("LinkBucket")
	f.linkedBuckets = append(f.linkedBuckets, input)
	return nil
}

func (f *fakeAdminClient) SetIndividualBucketQuota(_ context.Context, quota admin.QuotaSpec) error {
	if f.quotaErr != nil {
		return f.quotaErr
	}
	f.log.add("SetIndividualBucketQuota")
	f.quotas = append(f.quotas, quota)
	return nil
}

// createdBucket records one S3 CreateBucket call made through the fake creator, including the
// credentials it was built with so tests can assert owner-key vs admin-key paths.
type createdBucket struct {
	name               string
	locationConstraint string
	objectLockEnabled  bool
	accessKey          string
	secretKey          string
}

// versioningCall records one PutBucketVersioning invocation.
type versioningCall struct {
	name   string
	status string
}

// objectLockCall records one PutObjectLockConfiguration invocation.
type objectLockCall struct {
	name   string
	config objectLockConfig
}

// fakeS3Creator is an in-memory rgwS3BucketCreator factory+creator recording every S3 data-path call,
// so bucket reconciliation is unit-tested with zero network access.
type fakeS3Creator struct {
	mu            sync.Mutex
	log           *callLog
	created       []createdBucket
	versioned     []versioningCall
	objectLocks   []objectLockCall
	createErr     error
	versioningErr error
	objectLockErr error
}

// factory returns an s3CreatorFactory bound to this recorder.
func (f *fakeS3Creator) factory() s3CreatorFactory {
	return func(_ string, accessKey, secretKey string, _ *http.Client) rgwS3BucketCreator {
		return &boundFakeS3Creator{parent: f, accessKey: accessKey, secretKey: secretKey}
	}
}

// boundFakeS3Creator is one key pair's view of the shared recorder.
type boundFakeS3Creator struct {
	parent    *fakeS3Creator
	accessKey string
	secretKey string
}

func (b *boundFakeS3Creator) CreateBucket(_ context.Context, name, locationConstraint string, objectLockEnabled bool) error {
	f := b.parent
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return f.createErr
	}
	f.log.add("CreateBucket")
	f.created = append(f.created, createdBucket{
		name:               name,
		locationConstraint: locationConstraint,
		objectLockEnabled:  objectLockEnabled,
		accessKey:          b.accessKey,
		secretKey:          b.secretKey,
	})
	return nil
}

func (b *boundFakeS3Creator) PutBucketVersioning(_ context.Context, name, status string) error {
	f := b.parent
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.versioningErr != nil {
		return f.versioningErr
	}
	f.log.add("PutBucketVersioning")
	f.versioned = append(f.versioned, versioningCall{name: name, status: status})
	return nil
}

func (b *boundFakeS3Creator) PutObjectLockConfiguration(_ context.Context, name string, config objectLockConfig) error {
	f := b.parent
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.objectLockErr != nil {
		return f.objectLockErr
	}
	f.log.add("PutObjectLockConfiguration")
	f.objectLocks = append(f.objectLocks, objectLockCall{name: name, config: config})
	return nil
}

// recordingReporter captures every message and attribute value emitted, so tests can assert
// that no secret ever reaches the output boundary.
type recordingReporter struct {
	mu    sync.Mutex
	lines []string
}

func (r *recordingReporter) record(msg string, attrs []slog.Attr) {
	r.mu.Lock()
	defer r.mu.Unlock()
	parts := []string{msg}
	for _, attr := range attrs {
		parts = append(parts, attr.Key+"="+attr.Value.String())
	}
	r.lines = append(r.lines, strings.Join(parts, " "))
}

func (r *recordingReporter) all() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, "\n")
}

func (r *recordingReporter) Stage(_, startMsg string) ui.StageHandle {
	r.record(startMsg, nil)
	return recordingStage{reporter: r}
}
func (r *recordingReporter) Event(msg string, attrs ...slog.Attr) { r.record(msg, attrs) }
func (r *recordingReporter) Warn(msg string, attrs ...slog.Attr)  { r.record(msg, attrs) }
func (r *recordingReporter) Progress(_, msg string, attrs ...slog.Attr) {
	r.record(msg, attrs)
}
func (r *recordingReporter) WarnThrottled(_, msg string, attrs ...slog.Attr) {
	r.record(msg, attrs)
}
func (r *recordingReporter) StreamWriters(string) (io.Writer, io.Writer) {
	return io.Discard, io.Discard
}

type recordingStage struct{ reporter *recordingReporter }

func (s recordingStage) Done(msg string, attrs ...slog.Attr) { s.reporter.record(msg, attrs) }
func (s recordingStage) Fail(err error)                      { s.reporter.record(err.Error(), nil) }
