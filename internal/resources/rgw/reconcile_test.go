package rgw

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ceph/go-ceph/rgw/admin"
)

func boolPtr(b bool) *bool { return &b }

func int64Ptr(v int64) *int64 { return &v }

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

// Create-if-absent: an existing user is left completely untouched even when the declared spec
// differs from the live object. No create (or any mutation) is attempted.
func TestReconcileExistingUserLeftUntouched(t *testing.T) {
	existing := admin.User{ID: "app", DisplayName: "Live Name", MaxBuckets: intPointer(10)}
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return existing, nil },
	}
	// Spec deliberately differs from the live user.
	spec := rgwUserSpec{UID: "app", DisplayName: "Declared Name", MaxBuckets: intPointer(999), Caps: "buckets=read"}

	outcome, err := reconcileUser(context.Background(), client, spec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeExists {
		t.Fatalf("expected existing, got %v", outcome)
	}
	if len(client.created) != 0 {
		t.Fatalf("CreateUser must not be called for an existing user, got %d", len(client.created))
	}
}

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

// Create-if-absent: an existing account is left untouched (even with differing fields/tenant) and
// returned so the caller can seed the verifier cache. No create is attempted.
func TestReconcileAccountExistingLeftUntouched(t *testing.T) {
	existing := admin.Account{ID: "RGW00000000000000001", Name: "live", Tenant: "prod", MaxUsers: int64Ptr(5)}
	client := &fakeAdminClient{
		getAccount: func(string) (admin.Account, error) { return existing, nil },
	}
	// Spec differs (name, tenant, limit) — must still be ignored.
	spec := rgwAccountSpec{ID: "RGW00000000000000001", Name: "declared", Tenant: "dev", MaxUsers: int64Ptr(50)}

	outcome, account, err := reconcileAccount(context.Background(), client, spec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeExists {
		t.Fatalf("expected existing, got %v", outcome)
	}
	if len(client.createdAccounts) != 0 {
		t.Fatalf("CreateAccount must not be called for an existing account, got %d", len(client.createdAccounts))
	}
	if account.Name != "live" || account.Tenant != "prod" {
		t.Fatalf("expected the live account returned unchanged, got %+v", account)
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

// Create-if-absent: an existing account user is left untouched even if its declared account/fields
// differ. No create is attempted, and the account is not even verified (nothing to create).
func TestReconcileAccountUserExistingLeftUntouched(t *testing.T) {
	existing := admin.User{ID: "app", DisplayName: "live", AccountID: "RGW00000000000000009"}
	client := &fakeAdminClient{
		getUser: func(string) (admin.User, error) { return existing, nil },
		getAccount: func(string) (admin.Account, error) {
			t.Fatal("GetAccount must not be called when the account user already exists")
			return admin.Account{}, nil
		},
	}
	// Declares a different account_id and name; both must be ignored.
	spec := accountUserSpec("app", "RGW00000000000000001", true)
	spec.DisplayName = "declared"

	outcome, err := reconcileAccountUser(context.Background(), client, spec, newAccountVerifier(client))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != outcomeExists {
		t.Fatalf("expected existing, got %v", outcome)
	}
	if len(client.created) != 0 {
		t.Fatalf("CreateUser must not be called for an existing account user, got %d", len(client.created))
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
