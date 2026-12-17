package main

import (
	"strings"
	"testing"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
)

// The application registry must wire the RGW provider so RGWUser documents are claimed,
// validated in foreground pre-flight, and dispatched by the resources stage.
func TestResourceRegistryWiresRGWProvider(t *testing.T) {
	registry := resourceRegistry()

	known := registry.KnownKinds()
	if len(known) == 0 {
		t.Fatal("expected at least one known resource kind")
	}
	foundRGWUser := false
	for _, kind := range known {
		if kind == "RGWUser" {
			foundRGWUser = true
		}
	}
	if !foundRGWUser {
		t.Fatalf("RGWUser not claimed by any provider; known kinds: %v", known)
	}

	// A valid RGWUser document validates cleanly through the wired provider.
	valid := []manifest.RawResource{{
		Kind:     "RGWUser",
		DocIndex: 2,
		RawYAML:  []byte("kind: RGWUser\nspec:\n  uid: app\n  display_name: App User\n"),
	}}
	if err := registry.Validate(valid, &manifest.ParsedManifest{Resources: valid}); err != nil {
		t.Fatalf("valid RGWUser should pass pre-flight validation: %v", err)
	}

	// An invalid RGWUser (missing display_name) is rejected in foreground, referencing the doc.
	invalid := []manifest.RawResource{{
		Kind:     "RGWUser",
		DocIndex: 3,
		RawYAML:  []byte("kind: RGWUser\nspec:\n  uid: app\n"),
	}}
	err := registry.Validate(invalid, &manifest.ParsedManifest{Resources: invalid})
	if err == nil || !strings.Contains(err.Error(), "document 3") {
		t.Fatalf("expected validation error referencing document 3, got %v", err)
	}

	// An unknown kind — one no wired provider claims — is rejected in foreground, referencing
	// the offending document. CephFSVolume is a genuinely unclaimed kind (no CephFS provider is
	// wired yet), so this exercises the unknown-kind rejection rather than provider validation.
	unknown := []manifest.RawResource{{Kind: "CephFSVolume", DocIndex: 4}}
	err = registry.Validate(unknown, nil)
	if err == nil || !strings.Contains(err.Error(), "document 4") {
		t.Fatalf("expected unknown kind CephFSVolume to be rejected referencing document 4, got %v", err)
	}
}
