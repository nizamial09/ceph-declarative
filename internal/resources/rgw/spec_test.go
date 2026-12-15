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
