package rgw

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ceph/go-ceph/rgw/admin"
)

func boolPtr(b bool) *bool { return &b }

func TestReconcileCreatesWhenAbsent(t *testing.T) {
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return admin.User{}, admin.ErrNoSuchUser },
	}
	spec := rgwUserSpec{UID: "app", DisplayName: "App User", Email: "a@b.c"}

	outcome, err := reconcileUser(context.Background(), client, spec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeCreated {
		t.Fatalf("expected created, got %v", outcome)
	}
	if len(client.created) != 1 {
		t.Fatalf("expected one CreateUser call, got %d", len(client.created))
	}
	// GenerateKey defaults to true when unspecified.
	if client.created[0].GenerateKey == nil || !*client.created[0].GenerateKey {
		t.Fatal("expected GenerateKey to default to true")
	}
}

func TestReconcileCreateRespectsGenerateKeyFalse(t *testing.T) {
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return admin.User{}, admin.ErrNoSuchUser },
	}
	spec := rgwUserSpec{UID: "app", DisplayName: "App", GenerateKey: boolPtr(false)}

	if _, err := reconcileUser(context.Background(), client, spec); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if client.created[0].GenerateKey == nil || *client.created[0].GenerateKey {
		t.Fatal("expected GenerateKey=false to be honored")
	}
}

func TestReconcileNoOpWhenUnchanged(t *testing.T) {
	existing := admin.User{
		ID:          "app",
		DisplayName: "App User",
		Email:       "a@b.c",
		MaxBuckets:  intPointer(1000),
		Suspended:   intPointer(0),
	}
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return existing, nil },
	}
	spec := rgwUserSpec{
		UID:         "app",
		DisplayName: "App User",
		Email:       "a@b.c",
		MaxBuckets:  intPointer(1000),
		Suspended:   boolPtr(false),
	}

	outcome, err := reconcileUser(context.Background(), client, spec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeUnchanged {
		t.Fatalf("expected unchanged, got %v", outcome)
	}
	if len(client.modified) != 0 {
		t.Fatalf("ModifyUser must not be called when nothing drifts, got %d calls", len(client.modified))
	}
	if len(client.addedCaps) != 0 {
		t.Fatal("AddUserCap must not be called when no caps declared")
	}
}

func TestReconcileUpdatesOnDrift(t *testing.T) {
	existing := admin.User{ID: "app", DisplayName: "Old Name", MaxBuckets: intPointer(10)}
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return existing, nil },
	}
	spec := rgwUserSpec{UID: "app", DisplayName: "New Name", MaxBuckets: intPointer(50)}

	outcome, err := reconcileUser(context.Background(), client, spec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeUpdated {
		t.Fatalf("expected updated, got %v", outcome)
	}
	if len(client.modified) != 1 {
		t.Fatalf("expected one ModifyUser call, got %d", len(client.modified))
	}
	if client.modified[0].DisplayName != "New Name" {
		t.Fatalf("drift did not carry new display name: %+v", client.modified[0])
	}
	if client.modified[0].MaxBuckets == nil || *client.modified[0].MaxBuckets != 50 {
		t.Fatalf("drift did not carry new max_buckets: %+v", client.modified[0])
	}
}

func TestReconcileAddsMissingCaps(t *testing.T) {
	existing := admin.User{ID: "app", DisplayName: "App"}
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return existing, nil },
	}
	spec := rgwUserSpec{UID: "app", DisplayName: "App", Caps: "buckets=read;users=*"}

	outcome, err := reconcileUser(context.Background(), client, spec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeUpdated {
		t.Fatalf("expected updated, got %v", outcome)
	}
	if len(client.addedCaps) != 1 || client.addedCaps[0] != "app:buckets=read;users=*" {
		t.Fatalf("unexpected AddUserCap calls: %v", client.addedCaps)
	}
}

func int64Ptr(v int64) *int64 { return &v }

func TestReconcileAccountCreatesWhenAbsent(t *testing.T) {
	client := &fakeAdminClient{
		getAccount: func(string) (admin.Account, error) { return admin.Account{}, fmt.Errorf("NoSuchAccount") },
	}
	spec := rgwAccountSpec{ID: "RGW00000000000000001", Name: "analytics", Email: "a@b.c", MaxUsers: int64Ptr(10)}

	outcome, account, err := reconcileAccount(context.Background(), client, spec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeCreated || len(client.createdAccounts) != 1 {
		t.Fatalf("expected one created account, got outcome=%v created=%d", outcome, len(client.createdAccounts))
	}
	created := client.createdAccounts[0]
	if created.ID != spec.ID || created.Name != "analytics" {
		t.Fatalf("created account missing fields: %+v", created)
	}
	if created.MaxUsers == nil || *created.MaxUsers != 10 {
		t.Fatalf("created account missing max_users: %+v", created.MaxUsers)
	}
	if account.ID != spec.ID {
		t.Fatalf("returned account should echo the created account")
	}
}

func TestIsAccountNotFound(t *testing.T) {
	notFound := []error{
		admin.ErrNoSuchKey, // live RGW returns NoSuchKey for a missing account
		fmt.Errorf("NoSuchKey tx00000aac88a0cfc9f4b20-006b20f795-14199-default"),
		fmt.Errorf("NoSuchAccount"),
		fmt.Errorf("NoSuchEntity"),
	}
	for _, err := range notFound {
		if !isAccountNotFound(err) {
			t.Errorf("expected %v to be treated as account-not-found", err)
		}
	}
	for _, err := range []error{nil, fmt.Errorf("AccessDenied"), fmt.Errorf("connection refused")} {
		if isAccountNotFound(err) {
			t.Errorf("did not expect %v to be treated as account-not-found", err)
		}
	}
}

func TestReconcileAccountCreatesOnNoSuchKey(t *testing.T) {
	client := &fakeAdminClient{
		getAccount: func(string) (admin.Account, error) {
			return admin.Account{}, admin.ErrNoSuchKey
		},
	}
	spec := rgwAccountSpec{ID: "RGW00000000000000001", Name: "analytics"}

	outcome, _, err := reconcileAccount(context.Background(), client, spec)
	if err != nil {
		t.Fatalf("NoSuchKey must be treated as missing (create), got error: %v", err)
	}
	if outcome != outcomeCreated || len(client.createdAccounts) != 1 {
		t.Fatalf("expected account to be created on NoSuchKey, got outcome=%v created=%d", outcome, len(client.createdAccounts))
	}
}

func TestReconcileAccountNoOpWhenUnchanged(t *testing.T) {
	existing := admin.Account{ID: "RGW00000000000000001", Name: "analytics", Email: "a@b.c", MaxUsers: int64Ptr(10)}
	client := &fakeAdminClient{
		getAccount: func(string) (admin.Account, error) { return existing, nil },
	}
	spec := rgwAccountSpec{ID: "RGW00000000000000001", Name: "analytics", Email: "a@b.c", MaxUsers: int64Ptr(10)}

	outcome, _, err := reconcileAccount(context.Background(), client, spec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeUnchanged {
		t.Fatalf("expected unchanged, got %v", outcome)
	}
	if len(client.modifiedAccounts) != 0 {
		t.Fatalf("ModifyAccount must not be called when converged: %+v", client.modifiedAccounts)
	}
}

func TestReconcileAccountUpdatesOnDrift(t *testing.T) {
	existing := admin.Account{ID: "RGW00000000000000001", Name: "old", MaxUsers: int64Ptr(5)}
	client := &fakeAdminClient{
		getAccount: func(string) (admin.Account, error) { return existing, nil },
	}
	spec := rgwAccountSpec{ID: "RGW00000000000000001", Name: "new", MaxUsers: int64Ptr(20)}

	outcome, _, err := reconcileAccount(context.Background(), client, spec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeUpdated || len(client.modifiedAccounts) != 1 {
		t.Fatalf("expected one ModifyAccount call, got outcome=%v modified=%d", outcome, len(client.modifiedAccounts))
	}
	mod := client.modifiedAccounts[0]
	if mod.Name != "new" || mod.MaxUsers == nil || *mod.MaxUsers != 20 {
		t.Fatalf("drift did not carry declared fields: %+v", mod)
	}
}

func TestReconcileAccountRejectsTenantChange(t *testing.T) {
	existing := admin.Account{ID: "RGW00000000000000001", Name: "a", Tenant: "prod"}
	client := &fakeAdminClient{
		getAccount: func(string) (admin.Account, error) { return existing, nil },
	}
	spec := rgwAccountSpec{ID: "RGW00000000000000001", Name: "a", Tenant: "dev"}

	_, _, err := reconcileAccount(context.Background(), client, spec)
	if err == nil || !strings.Contains(err.Error(), "tenant cannot be changed") {
		t.Fatalf("expected tenant-immutability error, got %v", err)
	}
	if len(client.modifiedAccounts) != 0 {
		t.Fatal("must not modify an account whose tenant change is rejected")
	}
}

func TestVerifierReusesRecordedAccount(t *testing.T) {
	client := &fakeAdminClient{
		getAccount: func(string) (admin.Account, error) {
			t.Fatal("GetAccount must not be called for a recorded account")
			return admin.Account{}, nil
		},
	}
	verifier := newAccountVerifier(client)
	verifier.record(admin.Account{ID: "RGW00000000000000001", Tenant: "t1"})
	if err := verifier.verify(context.Background(), "RGW00000000000000001", "t1"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(client.accountGets) != 0 {
		t.Fatalf("recorded account must not trigger GetAccount, got %d", len(client.accountGets))
	}
}

func accountUserSpec(uid, accountID string, root bool) rgwAccountUserSpec {
	return rgwAccountUserSpec{UID: uid, DisplayName: uid, AccountID: accountID, AccountRoot: root}
}

func TestReconcileAccountUserMissingAccount(t *testing.T) {
	client := &fakeAdminClient{
		getAccount: func(string) (admin.Account, error) { return admin.Account{}, fmt.Errorf("NoSuchAccount") },
	}
	spec := accountUserSpec("acct-root", "RGW00000000000000001", true)
	_, err := reconcileAccountUser(context.Background(), client, spec, newAccountVerifier(client))
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected missing-account error, got %v", err)
	}
	if len(client.created) != 0 {
		t.Fatal("must not create a user when the account is missing")
	}
}

func TestReconcileAccountUserTenantMismatch(t *testing.T) {
	client := &fakeAdminClient{
		getAccount: func(id string) (admin.Account, error) { return admin.Account{ID: id, Tenant: "prod"}, nil },
	}
	spec := accountUserSpec("app", "RGW00000000000000001", false)
	spec.Tenant = "dev"
	_, err := reconcileAccountUser(context.Background(), client, spec, newAccountVerifier(client))
	if err == nil || !strings.Contains(err.Error(), "tenant") {
		t.Fatalf("expected tenant-mismatch error, got %v", err)
	}
}

func TestReconcileAccountUserCreatesRoot(t *testing.T) {
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return admin.User{}, admin.ErrNoSuchUser },
	}
	spec := accountUserSpec("acct-root", "RGW00000000000000001", true)

	outcome, err := reconcileAccountUser(context.Background(), client, spec, newAccountVerifier(client))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeCreated || len(client.created) != 1 {
		t.Fatalf("expected one created user, got outcome=%v created=%d", outcome, len(client.created))
	}
	created := client.created[0]
	if created.AccountID != "RGW00000000000000001" {
		t.Fatalf("created user missing account id: %+v", created)
	}
	if created.AccountRoot == nil || !*created.AccountRoot {
		t.Fatal("expected AccountRoot=true for root user")
	}
	if created.GenerateKey == nil || !*created.GenerateKey {
		t.Fatal("expected GenerateKey default true on create")
	}
}

func TestReconcileAccountUserCreatesNonRoot(t *testing.T) {
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return admin.User{}, admin.ErrNoSuchUser },
	}
	spec := accountUserSpec("app", "RGW00000000000000001", false)

	if _, err := reconcileAccountUser(context.Background(), client, spec, newAccountVerifier(client)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	created := client.created[0]
	if created.AccountRoot == nil || *created.AccountRoot {
		t.Fatalf("expected AccountRoot=false for non-root user, got %+v", created.AccountRoot)
	}
}

func TestReconcileAccountUserNoOpWhenUnchanged(t *testing.T) {
	existing := admin.User{ID: "app", DisplayName: "app", AccountID: "RGW00000000000000001"}
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return existing, nil },
	}
	spec := accountUserSpec("app", "RGW00000000000000001", false)

	outcome, err := reconcileAccountUser(context.Background(), client, spec, newAccountVerifier(client))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeUnchanged {
		t.Fatalf("expected unchanged, got %v", outcome)
	}
	if len(client.modified) != 0 {
		t.Fatalf("ModifyUser must not be called when nothing drifts: %+v", client.modified)
	}
}

func TestReconcileAccountUserDriftDoesNotRotateKeys(t *testing.T) {
	existing := admin.User{ID: "app", DisplayName: "old", AccountID: "RGW00000000000000001"}
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return existing, nil },
	}
	spec := accountUserSpec("app", "RGW00000000000000001", false)
	spec.DisplayName = "new"

	outcome, err := reconcileAccountUser(context.Background(), client, spec, newAccountVerifier(client))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeUpdated || len(client.modified) != 1 {
		t.Fatalf("expected one ModifyUser call, got outcome=%v modified=%d", outcome, len(client.modified))
	}
	if client.modified[0].GenerateKey != nil {
		t.Fatal("ModifyUser must never set GenerateKey (no key rotation)")
	}
}

func TestReconcileAccountUserAdoptsStandaloneUser(t *testing.T) {
	existing := admin.User{ID: "app", DisplayName: "app"} // no AccountID yet
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return existing, nil },
	}
	spec := accountUserSpec("app", "RGW00000000000000001", false)

	outcome, err := reconcileAccountUser(context.Background(), client, spec, newAccountVerifier(client))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeUpdated || len(client.modified) != 1 {
		t.Fatalf("expected adoption via ModifyUser, got outcome=%v modified=%d", outcome, len(client.modified))
	}
	if client.modified[0].AccountID != "RGW00000000000000001" {
		t.Fatalf("adoption did not set account id: %+v", client.modified[0])
	}
}

func TestReconcileAccountUserRejectsAccountChange(t *testing.T) {
	existing := admin.User{ID: "app", DisplayName: "app", AccountID: "RGW00000000000000009"}
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return existing, nil },
	}
	spec := accountUserSpec("app", "RGW00000000000000001", false)

	_, err := reconcileAccountUser(context.Background(), client, spec, newAccountVerifier(client))
	if err == nil || !strings.Contains(err.Error(), "cannot be moved") {
		t.Fatalf("expected account-change rejection, got %v", err)
	}
	if len(client.modified) != 0 {
		t.Fatal("must not modify a user whose account change is rejected")
	}
}

func TestAccountVerifierCachesPerAccount(t *testing.T) {
	client := &fakeAdminClient{
		getAccount: func(id string) (admin.Account, error) { return admin.Account{ID: id}, nil },
	}
	verifier := newAccountVerifier(client)
	for i := 0; i < 3; i++ {
		if err := verifier.verify(context.Background(), "RGW00000000000000001", ""); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if len(client.accountGets) != 1 {
		t.Fatalf("expected GetAccount to be called once (cached), got %d", len(client.accountGets))
	}
}

func TestReconcileSkipsSatisfiedCaps(t *testing.T) {
	existing := admin.User{
		ID:          "app",
		DisplayName: "App",
		Caps:        []admin.UserCapSpec{{Type: "buckets", Perm: "read"}, {Type: "users", Perm: "*"}},
	}
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return existing, nil },
	}
	// "users=read" is satisfied by existing "users=*".
	spec := rgwUserSpec{UID: "app", DisplayName: "App", Caps: "buckets=read;users=read"}

	outcome, err := reconcileUser(context.Background(), client, spec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeUnchanged {
		t.Fatalf("expected unchanged, got %v", outcome)
	}
	if len(client.addedCaps) != 0 {
		t.Fatalf("satisfied caps must not be re-added: %v", client.addedCaps)
	}
}
