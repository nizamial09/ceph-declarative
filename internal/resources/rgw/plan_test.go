package rgw

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ceph/go-ceph/rgw/admin"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/plan"
	"github.com/nizamial09/ceph-declarative/internal/resources"
)

// planResourceSet returns one of each declared kind, declared out of dependency order to prove
// Plan re-orders them (account -> root account user -> non-root account user -> user -> bucket).
func planResourceSet() []manifest.RawResource {
	return []manifest.RawResource{
		rgwBucketResource(1, "kind: RGWBucket\nspec:\n  name: data\n  owner: app\n  versioning: Enabled\n  object_lock:\n    enabled: true\n    mode: GOVERNANCE\n    retention_days: 30\n  quota:\n    max_size: 1GiB\n    max_objects: 100\n"),
		rgwUserResource(2, "kind: RGWUser\nspec:\n  uid: standalone\n  display_name: Standalone\n"),
		rgwAccountUserResource(3, "kind: RGWAccountUser\nspec:\n  uid: app\n  display_name: app-user\n  account_id: RGW00000000000000001\n"),
		rgwAccountUserResource(4, "kind: RGWAccountUser\nspec:\n  uid: acct-root\n  display_name: acct-root\n  account_id: RGW00000000000000001\n  account_root: true\n"),
		rgwAccountResource(5, "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: analytics\n"),
	}
}

func itemsByName(items []plan.Item) map[string]plan.Item {
	byName := make(map[string]plan.Item, len(items))
	for _, item := range items {
		byName[item.Kind+"/"+item.Name] = item
	}
	return byName
}

func TestPlanDay0ProjectsAllAsCreate(t *testing.T) {
	provider := New()

	items, err := provider.Plan(context.Background(), resources.PlanEnv{ClusterExists: false}, planResourceSet())
	if err != nil {
		t.Fatalf("Plan error: %v", err)
	}

	// Dependency ordering, with the account root user before the non-root user.
	wantOrder := []string{
		"RGWAccount/RGW00000000000000001",
		"RGWAccountUser/acct-root",
		"RGWAccountUser/app",
		"RGWUser/standalone",
		"RGWBucket/data",
	}
	if len(items) != len(wantOrder) {
		t.Fatalf("expected %d items, got %d: %+v", len(wantOrder), len(items), items)
	}
	for i, want := range wantOrder {
		got := items[i].Kind + "/" + items[i].Name
		if got != want {
			t.Fatalf("item %d = %q, want %q", i, got, want)
		}
		if items[i].Action != plan.ActionCreate {
			t.Errorf("%s should be create, got %s", got, items[i].Action)
		}
		if items[i].Reason != "cluster not yet bootstrapped" {
			t.Errorf("%s reason = %q", got, items[i].Reason)
		}
		if items[i].Provider != "rgw" || items[i].Stage != plan.StageResources {
			t.Errorf("%s has wrong provider/stage: %+v", got, items[i])
		}
	}

	byName := itemsByName(items)
	if !containsDetail(byName["RGWAccountUser/acct-root"].Details, "account_root=true") {
		t.Errorf("root account user missing account_root detail: %+v", byName["RGWAccountUser/acct-root"].Details)
	}
	bucketDetails := byName["RGWBucket/data"].Details
	for _, want := range []string{"owner=app", "versioning=Enabled", "object_lock=GOVERNANCE (30d)", "quota=max_size=1GiB,max_objects=100"} {
		if !containsDetail(bucketDetails, want) {
			t.Errorf("bucket details %v missing %q", bucketDetails, want)
		}
	}
}

func containsDetail(details []string, want string) bool {
	for _, detail := range details {
		if detail == want {
			return true
		}
	}
	return false
}

func TestPlanRGWServiceNotRunning(t *testing.T) {
	provider := New()
	// A reachable cluster, but no running RGW daemon (empty orch ps).
	commander := &fakeCommander{daemonsJSON: []byte("[]")}

	items, err := provider.Plan(context.Background(), resources.PlanEnv{ClusterExists: true, CephClient: commander}, planResourceSet())
	if err != nil {
		t.Fatalf("Plan error: %v", err)
	}
	if len(items) != 5 {
		t.Fatalf("expected 5 items, got %d", len(items))
	}
	for _, item := range items {
		if item.Action != plan.ActionCreate || item.Reason != "RGW service not yet running" {
			t.Errorf("%s/%s: got %s/%q, want create/\"RGW service not yet running\"", item.Kind, item.Name, item.Action, item.Reason)
		}
	}
}

func TestPlanLiveClusterMixesCreateAndNoop(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander() // cephdecl-admin exists; RGW running.

	fakeAdmin := &fakeAdminClient{
		getAccount: func(id string) (admin.Account, error) {
			return admin.Account{ID: id}, nil // account already exists
		},
		getUser: func(uid string) (admin.User, error) {
			if uid == "app" || uid == "acct-root" {
				return admin.User{ID: uid}, nil // account users already exist
			}
			return admin.User{}, admin.ErrNoSuchUser // standalone user missing
		},
		getBucket: func(b admin.Bucket) (admin.Bucket, error) {
			return admin.Bucket{}, admin.ErrNoSuchBucket // bucket missing
		},
	}

	provider := New()
	provider.newAdminClient = func(string, adminCredentials, admin.HTTPClient) (rgwAdminClient, error) {
		return fakeAdmin, nil
	}

	items, err := provider.Plan(context.Background(), resources.PlanEnv{ClusterExists: true, CephClient: commander}, planResourceSet())
	if err != nil {
		t.Fatalf("Plan error: %v", err)
	}

	byName := itemsByName(items)
	expect := map[string]plan.Action{
		"RGWAccount/RGW00000000000000001": plan.ActionNoop,
		"RGWAccountUser/acct-root":        plan.ActionNoop,
		"RGWAccountUser/app":              plan.ActionNoop,
		"RGWUser/standalone":              plan.ActionCreate,
		"RGWBucket/data":                  plan.ActionCreate,
	}
	for key, action := range expect {
		if byName[key].Action != action {
			t.Errorf("%s: got %s, want %s", key, byName[key].Action, action)
		}
	}
	// A noop resource must not advertise declared config it will not touch.
	if len(byName["RGWAccount/RGW00000000000000001"].Details) != 0 {
		t.Errorf("noop account should carry no details: %+v", byName["RGWAccount/RGW00000000000000001"].Details)
	}
	// A create resource keeps its declared config details.
	if !containsDetail(byName["RGWBucket/data"].Details, "owner=app") {
		t.Errorf("create bucket should keep details: %+v", byName["RGWBucket/data"].Details)
	}
}

func TestPlanLiveClusterWithoutAdminNeverMutates(t *testing.T) {
	// RGW is running, but cephdecl-admin does not exist. Plan must emit unknown and NEVER create
	// the admin, add caps, or touch the Admin Ops API.
	commander := &fakeCommander{
		mgrFunc: func(command map[string]any) ([]byte, error) {
			if command["prefix"] == "rgw admin" {
				params := paramsOf(command)
				if len(params) >= 2 && params[0] == "user" && params[1] == "info" {
					return nil, fmt.Errorf("could not fetch user info: no user info saved")
				}
				if len(params) >= 2 && (params[1] == "create" || params[0] == "caps") {
					t.Fatalf("plan must never mutate: unexpected mgr call %v", params)
				}
			}
			return nil, fmt.Errorf("unexpected mgr command: %v", command)
		},
		daemonsJSON:  []byte(`[{"daemon_type":"rgw","daemon_id":"foo.h1","hostname":"h1","service_name":"rgw.foo","ports":[80],"status_desc":"running"}]`),
		hostsJSON:    []byte(`[{"hostname":"h1","addr":"10.0.0.5"}]`),
		servicesJSON: []byte(`[{"service_type":"rgw","service_name":"rgw.foo","service_id":"foo","spec":{"ssl":false,"rgw_frontend_port":80}}]`),
	}

	provider := New()
	provider.newAdminClient = func(string, adminCredentials, admin.HTTPClient) (rgwAdminClient, error) {
		t.Fatal("plan must not build an Admin Ops client when cephdecl-admin is absent")
		return nil, nil
	}

	items, err := provider.Plan(context.Background(), resources.PlanEnv{ClusterExists: true, CephClient: commander}, planResourceSet())
	if err != nil {
		t.Fatalf("Plan error: %v", err)
	}
	if len(items) != 5 {
		t.Fatalf("expected 5 items, got %d", len(items))
	}
	for _, item := range items {
		if item.Action != plan.ActionUnknown {
			t.Errorf("%s/%s should be unknown, got %s", item.Kind, item.Name, item.Action)
		}
		if !strings.Contains(item.Reason, "cephdecl-admin not yet bootstrapped") {
			t.Errorf("%s/%s reason = %q", item.Kind, item.Name, item.Reason)
		}
	}
}

func TestPlanNeverLeaksSecrets(t *testing.T) {
	commander := bootstrapAndDiscoveryCommander()
	fakeAdmin := &fakeAdminClient{
		getAccount: func(id string) (admin.Account, error) { return admin.Account{ID: id}, nil },
		getUser:    func(string) (admin.User, error) { return admin.User{}, admin.ErrNoSuchUser },
		getBucket:  func(admin.Bucket) (admin.Bucket, error) { return admin.Bucket{}, admin.ErrNoSuchBucket },
	}
	provider := New()
	provider.newAdminClient = func(string, adminCredentials, admin.HTTPClient) (rgwAdminClient, error) {
		return fakeAdmin, nil
	}

	items, err := provider.Plan(context.Background(), resources.PlanEnv{ClusterExists: true, CephClient: commander}, planResourceSet())
	if err != nil {
		t.Fatalf("Plan error: %v", err)
	}
	result := plan.FormatText(plan.NewResult("fsid", true, items), plan.FormatOptions{Verbose: true})
	for _, secret := range []string{testAccessKey, testSecretKey} {
		if strings.Contains(result, secret) {
			t.Fatalf("plan output leaked a secret value")
		}
	}
}
