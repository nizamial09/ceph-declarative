package rgw

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ceph/go-ceph/rgw/admin"

	"github.com/nizamial09/ceph-declarative/internal/clients"
	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/resources"
)

// bootstrapAndDiscoveryCommander returns a fakeCommander that serves cephdecl-admin bootstrap
// (user info) and endpoint discovery for a single plaintext RGW service.
func bootstrapAndDiscoveryCommander() *fakeCommander {
	return &fakeCommander{
		mgrFunc: func(command map[string]any) ([]byte, error) {
			if command["prefix"] == "rgw admin" {
				params := paramsOf(command)
				if len(params) >= 2 && params[1] == "info" {
					return userInfoJSON(testAccessKey, testSecretKey), nil
				}
			}
			return nil, fmt.Errorf("unexpected mgr command: %v", command)
		},
		daemonsJSON:  []byte(`[{"daemon_type":"rgw","daemon_id":"foo.h1","hostname":"h1","service_name":"rgw.foo","ports":[80],"status_desc":"running"}]`),
		hostsJSON:    []byte(`[{"hostname":"h1","addr":"10.0.0.5"}]`),
		servicesJSON: []byte(`[{"service_type":"rgw","service_name":"rgw.foo","service_id":"foo","spec":{"ssl":false,"rgw_frontend_port":80}}]`),
	}
}

func TestProviderApplyReconcilesAndReportsWithoutLeakingSecrets(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	fakeAdmin := &fakeAdminClient{
		getUser: func(uid string) (admin.User, error) {
			if uid == "existing" {
				return admin.User{ID: "existing", DisplayName: "Existing"}, nil
			}
			return admin.User{}, admin.ErrNoSuchUser
		},
	}

	var factoryEndpoint string
	var factoryCreds adminCredentials
	provider := New()
	provider.newAdminClient = func(endpoint string, creds adminCredentials, _ admin.HTTPClient) (rgwAdminClient, error) {
		factoryEndpoint = endpoint
		factoryCreds = creds
		return fakeAdmin, nil
	}

	resourcesIn := []manifest.RawResource{
		rgwUserResource(1, "kind: RGWUser\nspec:\n  uid: newuser\n  display_name: New User\n"),
		rgwUserResource(2, "kind: RGWUser\nspec:\n  uid: existing\n  display_name: Existing\n"),
	}

	env := resources.Env{
		ClusterClient: commander,
		Runner:        &fakeRunner{},
		Reporter:      reporter,
	}
	if err := provider.Apply(context.Background(), env, resourcesIn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// The Admin Ops client was built against the discovered endpoint with bootstrapped creds.
	if factoryEndpoint != "http://10.0.0.5:80" {
		t.Fatalf("unexpected endpoint passed to factory: %q", factoryEndpoint)
	}
	if factoryCreds.accessKey != testAccessKey || factoryCreds.secretKey != testSecretKey {
		t.Fatal("factory did not receive bootstrapped credentials")
	}
	if len(fakeAdmin.created) != 1 || fakeAdmin.created[0].ID != "newuser" {
		t.Fatalf("expected one created user 'newuser', got %+v", fakeAdmin.created)
	}

	output := reporter.all()
	if !strings.Contains(output, "reconciled 2 RGW users (1 created, 1 unchanged)") {
		t.Fatalf("missing/incorrect summary in output:\n%s", output)
	}
	// Hard invariant: no key material ever reaches the reporter.
	if strings.Contains(output, testAccessKey) || strings.Contains(output, testSecretKey) {
		t.Fatalf("reporter output leaked key material:\n%s", output)
	}
}

func TestProviderApplyReconcilesAccountUsers(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	fakeAdmin := &fakeAdminClient{
		getAccount: func(id string) (admin.Account, error) { return admin.Account{ID: id}, nil },
		getUser:    func(string) (admin.User, error) { return admin.User{}, admin.ErrNoSuchUser },
	}
	provider := New()
	provider.newAdminClient = func(string, adminCredentials, admin.HTTPClient) (rgwAdminClient, error) {
		return fakeAdmin, nil
	}

	resourcesIn := []manifest.RawResource{
		rgwUserResource(1, "kind: RGWUser\nspec:\n  uid: standalone\n  display_name: Standalone\n"),
		rgwAccountUserResource(2, "kind: RGWAccountUser\nspec:\n  uid: acct-root\n  display_name: acct-root\n  account_id: RGW00000000000000001\n  account_root: true\n"),
		rgwAccountUserResource(3, "kind: RGWAccountUser\nspec:\n  uid: acct-app\n  display_name: acct-app\n  account_id: RGW00000000000000001\n"),
	}

	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	if err := provider.Apply(context.Background(), env, resourcesIn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fakeAdmin.created) != 3 {
		t.Fatalf("expected 3 created users, got %d", len(fakeAdmin.created))
	}
	// The account is verified once and cached across both account users.
	if len(fakeAdmin.accountGets) != 1 {
		t.Fatalf("expected account verified once (cached), got %d", len(fakeAdmin.accountGets))
	}
	output := reporter.all()
	if !strings.Contains(output, "reconciled 2 RGW account users (2 created), 1 RGW user (1 created)") {
		t.Fatalf("missing/incorrect combined summary:\n%s", output)
	}
}

func TestProviderApplyReconcilesAccountsBeforeUsers(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	fakeAdmin := &fakeAdminClient{
		getAccount: func(string) (admin.Account, error) { return admin.Account{}, fmt.Errorf("NoSuchAccount") },
	}
	// getUser proves ordering: by the time any account user is reconciled, its account must
	// already have been created.
	fakeAdmin.getUser = func(string) (admin.User, error) {
		if len(fakeAdmin.createdAccounts) == 0 {
			t.Fatal("account user reconciled before its account was created")
		}
		return admin.User{}, admin.ErrNoSuchUser
	}

	provider := New()
	provider.newAdminClient = func(string, adminCredentials, admin.HTTPClient) (rgwAdminClient, error) {
		return fakeAdmin, nil
	}

	// Note the manifest order: the account USER is declared BEFORE the account.
	resourcesIn := []manifest.RawResource{
		rgwAccountUserResource(1, "kind: RGWAccountUser\nspec:\n  uid: app\n  display_name: app\n  account_id: RGW00000000000000001\n"),
		rgwAccountResource(2, "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: analytics\n"),
	}

	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	if err := provider.Apply(context.Background(), env, resourcesIn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fakeAdmin.createdAccounts) != 1 || len(fakeAdmin.created) != 1 {
		t.Fatalf("expected 1 account + 1 user created, got accounts=%d users=%d", len(fakeAdmin.createdAccounts), len(fakeAdmin.created))
	}
	// The account was created once; the account user reused the recorded account (no extra GetAccount).
	if len(fakeAdmin.accountGets) != 1 {
		t.Fatalf("expected exactly one GetAccount (account reconcile only), got %d", len(fakeAdmin.accountGets))
	}
}

func TestProviderApplyAccountsIdempotentReRun(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	existingAccount := admin.Account{ID: "RGW00000000000000001", Name: "analytics"}
	existingUser := admin.User{ID: "app", DisplayName: "app", AccountID: "RGW00000000000000001"}

	fakeAdmin := &fakeAdminClient{
		getAccount: func(string) (admin.Account, error) { return existingAccount, nil },
		getUser:    func(string) (admin.User, error) { return existingUser, nil },
	}
	provider := New()
	provider.newAdminClient = func(string, adminCredentials, admin.HTTPClient) (rgwAdminClient, error) {
		return fakeAdmin, nil
	}
	reporter := &recordingReporter{}

	resourcesIn := []manifest.RawResource{
		rgwAccountResource(1, "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: analytics\n"),
		rgwAccountUserResource(2, "kind: RGWAccountUser\nspec:\n  uid: app\n  display_name: app\n  account_id: RGW00000000000000001\n"),
	}
	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	if err := provider.Apply(context.Background(), env, resourcesIn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fakeAdmin.modifiedAccounts) != 0 {
		t.Fatalf("ModifyAccount must not be called on an idempotent re-run: %+v", fakeAdmin.modifiedAccounts)
	}
	if len(fakeAdmin.createdAccounts) != 0 || len(fakeAdmin.created) != 0 {
		t.Fatal("nothing should be created on a converged re-run")
	}
	if !strings.Contains(reporter.all(), "reconciled 1 RGW account (1 unchanged), 1 RGW account user (1 unchanged)") {
		t.Fatalf("unexpected summary:\n%s", reporter.all())
	}
}

func TestProviderApplyCombinedAccountAndUsers(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	reporter := &recordingReporter{}

	fakeAdmin := &fakeAdminClient{
		getAccount: func(string) (admin.Account, error) { return admin.Account{}, fmt.Errorf("NoSuchAccount") },
		getUser:    func(string) (admin.User, error) { return admin.User{}, admin.ErrNoSuchUser },
	}
	provider := New()
	provider.newAdminClient = func(string, adminCredentials, admin.HTTPClient) (rgwAdminClient, error) {
		return fakeAdmin, nil
	}

	resourcesIn := []manifest.RawResource{
		rgwAccountResource(1, "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: analytics\n"),
		rgwAccountUserResource(2, "kind: RGWAccountUser\nspec:\n  uid: acct-root\n  display_name: acct-root\n  account_id: RGW00000000000000001\n  account_root: true\n"),
		rgwAccountUserResource(3, "kind: RGWAccountUser\nspec:\n  uid: acct-app\n  display_name: acct-app\n  account_id: RGW00000000000000001\n"),
	}
	env := resources.Env{ClusterClient: commander, Runner: &fakeRunner{}, Reporter: reporter}
	if err := provider.Apply(context.Background(), env, resourcesIn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fakeAdmin.createdAccounts) != 1 || len(fakeAdmin.created) != 2 {
		t.Fatalf("expected 1 account + 2 users, got accounts=%d users=%d", len(fakeAdmin.createdAccounts), len(fakeAdmin.created))
	}
	// Exactly one root among the created account users.
	roots := 0
	for _, user := range fakeAdmin.created {
		if user.AccountRoot != nil && *user.AccountRoot {
			roots++
		}
		if user.AccountID != "RGW00000000000000001" {
			t.Fatalf("created user not bound to account: %+v", user)
		}
	}
	if roots != 1 {
		t.Fatalf("expected exactly one root user, got %d", roots)
	}
	if !strings.Contains(reporter.all(), "reconciled 1 RGW account (1 created), 2 RGW account users (2 created)") {
		t.Fatalf("unexpected summary:\n%s", reporter.all())
	}
}

func TestProviderApplyRequiresCommander(t *testing.T) {
	provider := New()
	env := resources.Env{
		ClusterClient: plainClusterClient{},
		Runner:        &fakeRunner{},
		Reporter:      &recordingReporter{},
	}
	err := provider.Apply(context.Background(), env, []manifest.RawResource{
		rgwUserResource(1, "kind: RGWUser\nspec:\n  uid: app\n  display_name: App\n"),
	})
	if err == nil || !strings.Contains(err.Error(), "raw mgr/mon commands") {
		t.Fatalf("expected commander-capability error, got %v", err)
	}
}

// Ensure the real RADOS client type is accepted by the narrow commander interface (compile-time
// guard documenting the optional-interface contract the provider relies on).
var _ clusterCommander = (*clients.RADOSClusterClient)(nil)

func TestProviderMetadata(t *testing.T) {
	provider := New()
	if provider.Name() != "rgw" {
		t.Fatalf("unexpected name: %q", provider.Name())
	}
	if provider.Order() != providerOrder {
		t.Fatalf("unexpected order: %d", provider.Order())
	}
	kinds := provider.Kinds()
	if len(kinds) != 3 || kinds[0] != Kind || kinds[1] != AccountKind || kinds[2] != AccountDefinitionKind {
		t.Fatalf("unexpected kinds: %v", kinds)
	}
}
