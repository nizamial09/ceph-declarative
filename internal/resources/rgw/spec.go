// Package rgw is the concrete internal/resources.Provider for RADOS Gateway logical
// resources. It currently reconciles RGWUser documents (Ceph RGW Admin Ops API accounts)
// against a ready cluster, after storage-daemon deployment. It is a leaf protocol package:
// it imports the generic resources boundary, clients, manifest, and ui, but no core package
// imports it (the provider is wired into the registry at the command composition root).
//
// Secret hygiene is a hard invariant here: RGW access/secret keys (both the managed
// cephdecl-admin credential and every reconciled RGWUser account) are held only in memory
// for the lifetime of a single Apply. They are never logged, never formatted into errors,
// and never written to run state.
package rgw

import (
	"bytes"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
)

// rgwUserDocument is the strict decode target for a `kind: RGWUser` document. KnownFields is
// enabled during decode so an unknown or misspelled field fails fast in pre-flight.
type rgwUserDocument struct {
	Kind string      `yaml:"kind"`
	Spec rgwUserSpec `yaml:"spec"`
}

// rgwUserSpec is the declared desired state of a single RGW user. Optional scalars that have
// a meaningful "unset" state (distinct from their zero value) are pointers so the provider
// can tell "leave at RGW default" apart from "set to zero/false".
type rgwUserSpec struct {
	UID         string `yaml:"uid"`
	DisplayName string `yaml:"display_name"`
	Email       string `yaml:"email"`
	MaxBuckets  *int   `yaml:"max_buckets"`
	Suspended   *bool  `yaml:"suspended"`
	Caps        string `yaml:"caps"`
	GenerateKey *bool  `yaml:"generate_key"`
	ServiceID   string `yaml:"service_id"`

	// docIndex is the 1-based document position, carried for error messages. It is not a
	// YAML field; it is stamped from the RawResource during parsing.
	docIndex int `yaml:"-"`
}

// parseRGWUser strictly decodes one RawResource into an rgwUserSpec. Unknown YAML fields are
// rejected (KnownFields) so typos surface during pre-flight rather than silently no-op'ing.
func parseRGWUser(resource manifest.RawResource) (rgwUserSpec, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(resource.RawYAML))
	decoder.KnownFields(true)

	var document rgwUserDocument
	if err := decoder.Decode(&document); err != nil {
		return rgwUserSpec{}, fmt.Errorf("document %d: invalid RGWUser: %w", resource.DocIndex, err)
	}
	spec := document.Spec
	spec.docIndex = resource.DocIndex
	return spec, nil
}

// validateSpec checks a single parsed spec in isolation (required fields, bounds, cap
// formatting). Cross-resource checks (duplicate uid) live in the provider's Validate.
func (spec rgwUserSpec) validate() error {
	if strings.TrimSpace(spec.UID) == "" {
		return fmt.Errorf("document %d: RGWUser requires a non-empty spec.uid", spec.docIndex)
	}
	if strings.TrimSpace(spec.DisplayName) == "" {
		return fmt.Errorf("document %d: RGWUser %q requires a non-empty spec.display_name", spec.docIndex, spec.UID)
	}
	if spec.MaxBuckets != nil && *spec.MaxBuckets < -1 {
		return fmt.Errorf("document %d: RGWUser %q has invalid spec.max_buckets %d (must be >= -1; -1 means unlimited)", spec.docIndex, spec.UID, *spec.MaxBuckets)
	}
	if spec.Caps != "" {
		if err := validateCaps(spec.Caps); err != nil {
			return fmt.Errorf("document %d: RGWUser %q has invalid spec.caps: %w", spec.docIndex, spec.UID, err)
		}
	}
	return nil
}

// capPair is a single parsed "type=perm" capability.
type capPair struct {
	capType string
	perm    string
}

// parseCaps splits a caps string ("type=perm;type=perm") into normalized pairs. It returns an
// error on any malformed pair so both Validate and reconciliation share one parser.
func parseCaps(caps string) ([]capPair, error) {
	var pairs []capPair
	for _, segment := range strings.Split(caps, ";") {
		trimmed := strings.TrimSpace(segment)
		if trimmed == "" {
			continue
		}
		key, value, found := strings.Cut(trimmed, "=")
		if !found {
			return nil, fmt.Errorf("capability %q is not in type=perm form", trimmed)
		}
		capType := strings.TrimSpace(key)
		perm := strings.TrimSpace(value)
		if capType == "" || perm == "" {
			return nil, fmt.Errorf("capability %q is not in type=perm form", trimmed)
		}
		pairs = append(pairs, capPair{capType: capType, perm: perm})
	}
	return pairs, nil
}

// validateCaps reports whether caps is a well-formed, non-empty "type=perm;..." list.
func validateCaps(caps string) error {
	pairs, err := parseCaps(caps)
	if err != nil {
		return err
	}
	if len(pairs) == 0 {
		return fmt.Errorf("caps %q contains no type=perm pairs", caps)
	}
	return nil
}
