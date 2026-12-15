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
	if !strings.Contains(output, "2 RGW users reconciled (1 created, 0 updated, 1 unchanged)") {
		t.Fatalf("missing/incorrect summary in output:\n%s", output)
	}
	// Hard invariant: no key material ever reaches the reporter.
	if strings.Contains(output, testAccessKey) || strings.Contains(output, testSecretKey) {
		t.Fatalf("reporter output leaked key material:\n%s", output)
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
	if len(provider.Kinds()) != 1 || provider.Kinds()[0] != Kind {
		t.Fatalf("unexpected kinds: %v", provider.Kinds())
	}
}
