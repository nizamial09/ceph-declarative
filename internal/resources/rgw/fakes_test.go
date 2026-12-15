package rgw

import (
	"context"
	"fmt"
	"io"
	"log/slog"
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

// fakeAdminClient is a configurable rgwAdminClient recording calls so reconciliation can be
// asserted without a live RGW.
type fakeAdminClient struct {
	getUser          func(uid string) (admin.User, error)
	getAccount       func(accountID string) (admin.Account, error)
	createErr        error
	modifyErr        error
	addCapErr        error
	createAccountErr error
	modifyAccountErr error
	created          []admin.User
	modified         []admin.User
	addedCaps        []string
	getCalls         int
	accountGets      []string
	createdAccounts  []admin.Account
	modifiedAccounts []admin.Account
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

func (f *fakeAdminClient) ModifyAccount(_ context.Context, account admin.Account) (admin.Account, error) {
	if f.modifyAccountErr != nil {
		return admin.Account{}, f.modifyAccountErr
	}
	f.modifiedAccounts = append(f.modifiedAccounts, account)
	return account, nil
}

func (f *fakeAdminClient) CreateUser(_ context.Context, user admin.User) (admin.User, error) {
	if f.createErr != nil {
		return admin.User{}, f.createErr
	}
	f.created = append(f.created, user)
	return user, nil
}

func (f *fakeAdminClient) ModifyUser(_ context.Context, user admin.User) (admin.User, error) {
	if f.modifyErr != nil {
		return admin.User{}, f.modifyErr
	}
	f.modified = append(f.modified, user)
	return user, nil
}

func (f *fakeAdminClient) AddUserCap(_ context.Context, uid, caps string) ([]admin.UserCapSpec, error) {
	if f.addCapErr != nil {
		return nil, f.addCapErr
	}
	f.addedCaps = append(f.addedCaps, uid+":"+caps)
	return nil, nil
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
