package rgw

import (
	"strings"
	"testing"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
)

func rgwUserResource(docIndex int, body string) manifest.RawResource {
	return manifest.RawResource{Kind: Kind, DocIndex: docIndex, RawYAML: []byte(body)}
}

func TestProviderValidate(t *testing.T) {
	provider := New()

	cases := []struct {
		name       string
		resources  []manifest.RawResource
		wantErr    bool
		errSubstrs []string
	}{
		{
			name: "valid minimal",
			resources: []manifest.RawResource{
				rgwUserResource(1, "kind: RGWUser\nspec:\n  uid: app\n  display_name: App User\n"),
			},
		},
		{
			name: "valid full",
			resources: []manifest.RawResource{
				rgwUserResource(1, "kind: RGWUser\nspec:\n  uid: app\n  display_name: App User\n  email: a@b.c\n  max_buckets: 1000\n  suspended: false\n  caps: \"buckets=read;users=*\"\n  generate_key: true\n  service_id: foo\n"),
			},
		},
		{
			name: "unknown field rejected",
			resources: []manifest.RawResource{
				rgwUserResource(3, "kind: RGWUser\nspec:\n  uid: app\n  display_name: App\n  bogus_field: 1\n"),
			},
			wantErr:    true,
			errSubstrs: []string{"document 3"},
		},
		{
			name: "missing uid",
			resources: []manifest.RawResource{
				rgwUserResource(2, "kind: RGWUser\nspec:\n  display_name: App\n"),
			},
			wantErr:    true,
			errSubstrs: []string{"document 2", "spec.uid"},
		},
		{
			name: "missing display_name",
			resources: []manifest.RawResource{
				rgwUserResource(4, "kind: RGWUser\nspec:\n  uid: app\n"),
			},
			wantErr:    true,
			errSubstrs: []string{"document 4", "spec.display_name"},
		},
		{
			name: "duplicate uid",
			resources: []manifest.RawResource{
				rgwUserResource(1, "kind: RGWUser\nspec:\n  uid: app\n  display_name: One\n"),
				rgwUserResource(5, "kind: RGWUser\nspec:\n  uid: app\n  display_name: Two\n"),
			},
			wantErr:    true,
			errSubstrs: []string{"document 5", "duplicate", "document 1"},
		},
		{
			name: "max_buckets below -1",
			resources: []manifest.RawResource{
				rgwUserResource(6, "kind: RGWUser\nspec:\n  uid: app\n  display_name: App\n  max_buckets: -2\n"),
			},
			wantErr:    true,
			errSubstrs: []string{"document 6", "max_buckets"},
		},
		{
			name: "max_buckets -1 unlimited is valid",
			resources: []manifest.RawResource{
				rgwUserResource(7, "kind: RGWUser\nspec:\n  uid: app\n  display_name: App\n  max_buckets: -1\n"),
			},
		},
		{
			name: "invalid caps",
			resources: []manifest.RawResource{
				rgwUserResource(8, "kind: RGWUser\nspec:\n  uid: app\n  display_name: App\n  caps: \"buckets\"\n"),
			},
			wantErr:    true,
			errSubstrs: []string{"document 8", "caps"},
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

func rgwAccountUserResource(docIndex int, body string) manifest.RawResource {
	return manifest.RawResource{Kind: AccountKind, DocIndex: docIndex, RawYAML: []byte(body)}
}

func TestProviderValidateAccountUsers(t *testing.T) {
	provider := New()

	const validRoot = "kind: RGWAccountUser\nspec:\n  uid: acct-root\n  display_name: acct-root\n  account_id: RGW00000000000000001\n  account_root: true\n"
	const validNonRoot = "kind: RGWAccountUser\nspec:\n  uid: app\n  display_name: app-user\n  account_id: RGW00000000000000001\n"

	cases := []struct {
		name       string
		resources  []manifest.RawResource
		wantErr    bool
		errSubstrs []string
	}{
		{
			name:      "valid root user",
			resources: []manifest.RawResource{rgwAccountUserResource(1, validRoot)},
		},
		{
			name:      "valid non-root user (account_root omitted)",
			resources: []manifest.RawResource{rgwAccountUserResource(1, validNonRoot)},
		},
		{
			name:       "invalid account_id format",
			resources:  []manifest.RawResource{rgwAccountUserResource(2, "kind: RGWAccountUser\nspec:\n  uid: app\n  display_name: app\n  account_id: ACCT123\n")},
			wantErr:    true,
			errSubstrs: []string{"document 2", "account_id"},
		},
		{
			name:       "account_id wrong digit count",
			resources:  []manifest.RawResource{rgwAccountUserResource(3, "kind: RGWAccountUser\nspec:\n  uid: app\n  display_name: app\n  account_id: RGW123\n")},
			wantErr:    true,
			errSubstrs: []string{"document 3", "account_id"},
		},
		{
			name:       "display_name with spaces rejected",
			resources:  []manifest.RawResource{rgwAccountUserResource(4, "kind: RGWAccountUser\nspec:\n  uid: app\n  display_name: \"App User\"\n  account_id: RGW00000000000000001\n")},
			wantErr:    true,
			errSubstrs: []string{"document 4", "display_name", "spaces"},
		},
		{
			name:       "missing account_id",
			resources:  []manifest.RawResource{rgwAccountUserResource(5, "kind: RGWAccountUser\nspec:\n  uid: app\n  display_name: app\n")},
			wantErr:    true,
			errSubstrs: []string{"document 5", "account_id"},
		},
		{
			name:       "unknown field rejected",
			resources:  []manifest.RawResource{rgwAccountUserResource(6, "kind: RGWAccountUser\nspec:\n  uid: app\n  display_name: app\n  account_id: RGW00000000000000001\n  bogus: 1\n")},
			wantErr:    true,
			errSubstrs: []string{"document 6"},
		},
		{
			name: "cross-kind duplicate uid rejected",
			resources: []manifest.RawResource{
				rgwUserResource(1, "kind: RGWUser\nspec:\n  uid: app\n  display_name: App\n"),
				rgwAccountUserResource(7, "kind: RGWAccountUser\nspec:\n  uid: app\n  display_name: app\n  account_id: RGW00000000000000001\n"),
			},
			wantErr:    true,
			errSubstrs: []string{"document 7", "duplicate", "document 1"},
		},
		{
			name: "same uid different tenant allowed",
			resources: []manifest.RawResource{
				rgwAccountUserResource(1, "kind: RGWAccountUser\nspec:\n  uid: app\n  display_name: app\n  account_id: RGW00000000000000001\n  tenant: t1\n"),
				rgwAccountUserResource(2, "kind: RGWAccountUser\nspec:\n  uid: app\n  display_name: app\n  account_id: RGW00000000000000002\n  tenant: t2\n"),
			},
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

func rgwAccountResource(docIndex int, body string) manifest.RawResource {
	return manifest.RawResource{Kind: AccountDefinitionKind, DocIndex: docIndex, RawYAML: []byte(body)}
}

func TestProviderValidateAccounts(t *testing.T) {
	provider := New()

	const validAccount = "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: analytics\n  email: analytics@example.com\n"

	cases := []struct {
		name       string
		resources  []manifest.RawResource
		wantErr    bool
		errSubstrs []string
	}{
		{
			name:      "valid account",
			resources: []manifest.RawResource{rgwAccountResource(1, validAccount)},
		},
		{
			name:      "valid with all limits",
			resources: []manifest.RawResource{rgwAccountResource(1, "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: a\n  max_users: 100\n  max_roles: -1\n  max_groups: 0\n  max_buckets: 1000\n  max_access_keys: 4\n")},
		},
		{
			name:       "invalid id format",
			resources:  []manifest.RawResource{rgwAccountResource(2, "kind: RGWAccount\nspec:\n  id: ACC1\n  name: a\n")},
			wantErr:    true,
			errSubstrs: []string{"document 2", "spec.id"},
		},
		{
			name:       "empty name",
			resources:  []manifest.RawResource{rgwAccountResource(3, "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: \"  \"\n")},
			wantErr:    true,
			errSubstrs: []string{"document 3", "spec.name"},
		},
		{
			name:       "invalid email",
			resources:  []manifest.RawResource{rgwAccountResource(4, "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: a\n  email: not-an-email\n")},
			wantErr:    true,
			errSubstrs: []string{"document 4", "spec.email"},
		},
		{
			name:       "invalid tenant with separator",
			resources:  []manifest.RawResource{rgwAccountResource(5, "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: a\n  tenant: \"ten$ant\"\n")},
			wantErr:    true,
			errSubstrs: []string{"document 5", "spec.tenant"},
		},
		{
			name:       "max limit below -1",
			resources:  []manifest.RawResource{rgwAccountResource(6, "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: a\n  max_buckets: -2\n")},
			wantErr:    true,
			errSubstrs: []string{"document 6", "max_buckets"},
		},
		{
			name: "duplicate id",
			resources: []manifest.RawResource{
				rgwAccountResource(1, "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: one\n"),
				rgwAccountResource(7, "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: two\n"),
			},
			wantErr:    true,
			errSubstrs: []string{"document 7", "duplicate", "spec.id"},
		},
		{
			name: "duplicate email across tenants (case-insensitive)",
			resources: []manifest.RawResource{
				rgwAccountResource(1, "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: one\n  email: Ops@Example.com\n  tenant: t1\n"),
				rgwAccountResource(8, "kind: RGWAccount\nspec:\n  id: RGW00000000000000002\n  name: two\n  email: ops@example.com\n  tenant: t2\n"),
			},
			wantErr:    true,
			errSubstrs: []string{"document 8", "spec.email"},
		},
		{
			name:       "unknown field rejected",
			resources:  []manifest.RawResource{rgwAccountResource(9, "kind: RGWAccount\nspec:\n  id: RGW00000000000000001\n  name: a\n  bogus: 1\n")},
			wantErr:    true,
			errSubstrs: []string{"document 9"},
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

func TestProviderValidateCrossResource(t *testing.T) {
	provider := New()

	account := func(doc int, id, tenant, serviceID string, maxUsers string) manifest.RawResource {
		body := "kind: RGWAccount\nspec:\n  id: " + id + "\n  name: acct\n"
		if tenant != "" {
			body += "  tenant: " + tenant + "\n"
		}
		if serviceID != "" {
			body += "  service_id: " + serviceID + "\n"
		}
		if maxUsers != "" {
			body += "  max_users: " + maxUsers + "\n"
		}
		return rgwAccountResource(doc, body)
	}
	accountUser := func(doc int, uid, accountID, tenant, serviceID string) manifest.RawResource {
		body := "kind: RGWAccountUser\nspec:\n  uid: " + uid + "\n  display_name: " + uid + "\n  account_id: " + accountID + "\n"
		if tenant != "" {
			body += "  tenant: " + tenant + "\n"
		}
		if serviceID != "" {
			body += "  service_id: " + serviceID + "\n"
		}
		return rgwAccountUserResource(doc, body)
	}

	cases := []struct {
		name       string
		resources  []manifest.RawResource
		wantErr    bool
		errSubstrs []string
	}{
		{
			name: "valid combined manifest",
			resources: []manifest.RawResource{
				account(1, "RGW00000000000000001", "t1", "foo", "10"),
				accountUser(2, "root", "RGW00000000000000001", "t1", "foo"),
				accountUser(3, "app", "RGW00000000000000001", "t1", "foo"),
			},
		},
		{
			name: "tenant mismatch rejected",
			resources: []manifest.RawResource{
				account(1, "RGW00000000000000001", "t1", "", ""),
				accountUser(2, "app", "RGW00000000000000001", "t2", ""),
			},
			wantErr:    true,
			errSubstrs: []string{"document 2", "tenant"},
		},
		{
			name: "service_id mismatch rejected",
			resources: []manifest.RawResource{
				account(1, "RGW00000000000000001", "", "foo", ""),
				accountUser(2, "app", "RGW00000000000000001", "", "bar"),
			},
			wantErr:    true,
			errSubstrs: []string{"document 2", "service_id"},
		},
		{
			name: "max_users exceeded rejected",
			resources: []manifest.RawResource{
				account(1, "RGW00000000000000001", "", "", "1"),
				accountUser(2, "a", "RGW00000000000000001", "", ""),
				accountUser(3, "b", "RGW00000000000000001", "", ""),
			},
			wantErr:    true,
			errSubstrs: []string{"document 1", "max_users"},
		},
		{
			name: "external pre-existing account_id accepted",
			resources: []manifest.RawResource{
				accountUser(2, "app", "RGW00000000000000099", "whatever", "svc"),
			},
		},
		{
			name: "max_users unlimited (-1) allows many users",
			resources: []manifest.RawResource{
				account(1, "RGW00000000000000001", "", "", "-1"),
				accountUser(2, "a", "RGW00000000000000001", "", ""),
				accountUser(3, "b", "RGW00000000000000001", "", ""),
			},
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

func TestParseCaps(t *testing.T) {
	pairs, err := parseCaps("buckets=read; users=*")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pairs) != 2 || pairs[0] != (capPair{"buckets", "read"}) || pairs[1] != (capPair{"users", "*"}) {
		t.Fatalf("unexpected pairs: %+v", pairs)
	}
	for _, bad := range []string{"buckets", "=read", "buckets=", ""} {
		if err := validateCaps(bad); err == nil {
			t.Errorf("expected %q to be rejected", bad)
		}
	}
}
