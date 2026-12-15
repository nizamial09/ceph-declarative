package rgw

import (
	"context"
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
