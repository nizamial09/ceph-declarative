// Package rgw is the concrete internal/resources.Provider for RADOS Gateway logical
// resources. It reconciles RGWUser documents (standalone RGW users) and RGWAccountUser
// documents (IAM account root and non-root users) over the Ceph RGW Admin Ops API, against a
// ready cluster, after storage-daemon deployment. It is a leaf protocol package:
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
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
)

// accountIDPattern matches a Ceph RGW account id: the literal "RGW" followed by 17 digits.
var accountIDPattern = regexp.MustCompile(`^RGW[0-9]{17}$`)

// iamNamePattern matches a Ceph IAM user name (display_name for account users): word
// characters plus a small set of symbols, and notably no spaces.
var iamNamePattern = regexp.MustCompile(`^[\w+=,.@-]+$`)

// emailPattern is a basic RFC-style sanity check: non-empty local and domain parts separated by
// a single @, a dot in the domain, and no whitespace.
var emailPattern = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)

// bucketNamePattern enforces the S3 bucket naming rules cephdecl validates in pre-flight:
// lowercase letters, digits, hyphens and dots only, starting and ending with a lowercase letter
// or digit. Length and the consecutive-dot / IPv4 rules are checked separately.
var bucketNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*[a-z0-9]$`)

// ipv4Pattern matches a dotted-quad so bucket names formatted as an IPv4 address are rejected
// (S3 forbids them because they collide with virtual-host addressing).
var ipv4Pattern = regexp.MustCompile(`^(\d{1,3}\.){3}\d{1,3}$`)

// tenantHasInvalidChars is the shared tenant validation predicate: an RGW tenant may not contain
// whitespace or the $ / : separators Ceph uses to compose tenant-qualified identifiers.
func tenantHasInvalidChars(tenant string) bool {
	return strings.ContainsAny(tenant, " \t\n\r$:")
}

// validateBucketName checks a name against the standard S3 bucket naming rules: 3–63 characters,
// lowercase letters/digits/hyphens/dots only, start and end alphanumeric, no consecutive dots,
// and not formatted as an IPv4 address.
func validateBucketName(name string) error {
	if len(name) < 3 || len(name) > 63 {
		return fmt.Errorf("must be 3-63 characters long")
	}
	if !bucketNamePattern.MatchString(name) {
		return fmt.Errorf("must contain only lowercase letters, digits, hyphens and dots, and start and end with a letter or digit")
	}
	if strings.Contains(name, "..") {
		return fmt.Errorf("must not contain consecutive dots")
	}
	if ipv4Pattern.MatchString(name) {
		return fmt.Errorf("must not be formatted as an IPv4 address")
	}
	return nil
}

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

// validate checks a single parsed RGWUser spec in isolation (required fields, bounds, cap
// formatting). Cross-resource checks (duplicate uid) live in the provider's Validate.
func (spec rgwUserSpec) validate() error {
	if strings.TrimSpace(spec.UID) == "" {
		return fmt.Errorf("document %d: RGWUser requires a non-empty spec.uid", spec.docIndex)
	}
	if strings.TrimSpace(spec.DisplayName) == "" {
		return fmt.Errorf("document %d: RGWUser %q requires a non-empty spec.display_name", spec.docIndex, spec.UID)
	}
	return spec.validateBounds("RGWUser")
}

// validateBounds checks the kind-neutral numeric/cap constraints shared by RGWUser and
// RGWAccountUser. kindName is used only for clear, kind-specific error text.
func (spec rgwUserSpec) validateBounds(kindName string) error {
	if spec.MaxBuckets != nil && *spec.MaxBuckets < -1 {
		return fmt.Errorf("document %d: %s %q has invalid spec.max_buckets %d (must be >= -1; -1 means unlimited)", spec.docIndex, kindName, spec.UID, *spec.MaxBuckets)
	}
	if spec.Caps != "" {
		if err := validateCaps(spec.Caps); err != nil {
			return fmt.Errorf("document %d: %s %q has invalid spec.caps: %w", spec.docIndex, kindName, spec.UID, err)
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

// rgwAccountUserDocument is the strict decode target for a `kind: RGWAccountUser` document.
type rgwAccountUserDocument struct {
	Kind string             `yaml:"kind"`
	Spec rgwAccountUserSpec `yaml:"spec"`
}

// rgwAccountUserSpec is the declared desired state of a single RGW IAM account user — either an
// account root user (AccountRoot true) or a non-root IAM user (AccountRoot false). It carries
// the same common fields as rgwUserSpec plus the account binding (AccountID, AccountRoot,
// Tenant). The common fields are duplicated (rather than embedded) so the shared helpers can be
// reused via base() without YAML inline edge cases.
type rgwAccountUserSpec struct {
	UID         string `yaml:"uid"`
	DisplayName string `yaml:"display_name"`
	Email       string `yaml:"email"`
	MaxBuckets  *int   `yaml:"max_buckets"`
	Suspended   *bool  `yaml:"suspended"`
	Caps        string `yaml:"caps"`
	GenerateKey *bool  `yaml:"generate_key"`
	ServiceID   string `yaml:"service_id"`

	AccountID   string `yaml:"account_id"`
	AccountRoot bool   `yaml:"account_root"`
	Tenant      string `yaml:"tenant"`

	docIndex int `yaml:"-"`
}

// base projects the common user fields so RGWAccountUser can reuse rgwUserSpec's helpers
// (validateBounds, toCreateUser).
func (spec rgwAccountUserSpec) base() rgwUserSpec {
	return rgwUserSpec{
		UID:         spec.UID,
		DisplayName: spec.DisplayName,
		Email:       spec.Email,
		MaxBuckets:  spec.MaxBuckets,
		Suspended:   spec.Suspended,
		Caps:        spec.Caps,
		GenerateKey: spec.GenerateKey,
		ServiceID:   spec.ServiceID,
		docIndex:    spec.docIndex,
	}
}

// parseRGWAccountUser strictly decodes one RawResource into an rgwAccountUserSpec, rejecting
// unknown YAML fields so typos surface in pre-flight.
func parseRGWAccountUser(resource manifest.RawResource) (rgwAccountUserSpec, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(resource.RawYAML))
	decoder.KnownFields(true)

	var document rgwAccountUserDocument
	if err := decoder.Decode(&document); err != nil {
		return rgwAccountUserSpec{}, fmt.Errorf("document %d: invalid RGWAccountUser: %w", resource.DocIndex, err)
	}
	spec := document.Spec
	spec.docIndex = resource.DocIndex
	return spec, nil
}

// rgwAccountDocument is the strict decode target for a `kind: RGWAccount` document.
type rgwAccountDocument struct {
	Kind string         `yaml:"kind"`
	Spec rgwAccountSpec `yaml:"spec"`
}

// rgwAccountSpec is the declared desired state of a single RGW account. Limit fields are
// pointers (nil = leave at RGW default) and map 1:1 onto admin.Account's *int64 fields in the
// pinned go-ceph version.
type rgwAccountSpec struct {
	ID            string `yaml:"id"`
	Name          string `yaml:"name"`
	Email         string `yaml:"email"`
	Tenant        string `yaml:"tenant"`
	MaxUsers      *int64 `yaml:"max_users"`
	MaxRoles      *int64 `yaml:"max_roles"`
	MaxGroups     *int64 `yaml:"max_groups"`
	MaxBuckets    *int64 `yaml:"max_buckets"`
	MaxAccessKeys *int64 `yaml:"max_access_keys"`
	ServiceID     string `yaml:"service_id"`

	docIndex int `yaml:"-"`
}

// parseRGWAccount strictly decodes one RawResource into an rgwAccountSpec, rejecting unknown
// YAML fields so typos surface in pre-flight.
func parseRGWAccount(resource manifest.RawResource) (rgwAccountSpec, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(resource.RawYAML))
	decoder.KnownFields(true)

	var document rgwAccountDocument
	if err := decoder.Decode(&document); err != nil {
		return rgwAccountSpec{}, fmt.Errorf("document %d: invalid RGWAccount: %w", resource.DocIndex, err)
	}
	spec := document.Spec
	spec.docIndex = resource.DocIndex
	return spec, nil
}

// limits returns the account's five optional limits paired with field names, for uniform
// bounds validation.
func (spec rgwAccountSpec) limits() []struct {
	name  string
	value *int64
} {
	return []struct {
		name  string
		value *int64
	}{
		{"max_users", spec.MaxUsers},
		{"max_roles", spec.MaxRoles},
		{"max_groups", spec.MaxGroups},
		{"max_buckets", spec.MaxBuckets},
		{"max_access_keys", spec.MaxAccessKeys},
	}
}

// validate checks a single RGWAccount spec in isolation: id format, required name, email/tenant
// formats, and limit bounds (>= -1).
func (spec rgwAccountSpec) validate() error {
	if strings.TrimSpace(spec.ID) == "" {
		return fmt.Errorf("document %d: RGWAccount requires spec.id", spec.docIndex)
	}
	if !accountIDPattern.MatchString(spec.ID) {
		return fmt.Errorf("document %d: RGWAccount %q has invalid spec.id (must match ^RGW[0-9]{17}$)", spec.docIndex, spec.ID)
	}
	if strings.TrimSpace(spec.Name) == "" {
		return fmt.Errorf("document %d: RGWAccount %q requires a non-empty spec.name", spec.docIndex, spec.ID)
	}
	if spec.Email != "" && !emailPattern.MatchString(spec.Email) {
		return fmt.Errorf("document %d: RGWAccount %q has invalid spec.email %q", spec.docIndex, spec.ID, spec.Email)
	}
	if spec.Tenant != "" && tenantHasInvalidChars(spec.Tenant) {
		return fmt.Errorf("document %d: RGWAccount %q has invalid spec.tenant %q (no whitespace or $ / : separators)", spec.docIndex, spec.ID, spec.Tenant)
	}
	for _, limit := range spec.limits() {
		if limit.value != nil && *limit.value < -1 {
			return fmt.Errorf("document %d: RGWAccount %q has invalid spec.%s %d (must be >= -1; -1 means unlimited)", spec.docIndex, spec.ID, limit.name, *limit.value)
		}
	}
	return nil
}

// validate checks a single RGWAccountUser spec in isolation: required fields, the account id
// and IAM name formats, and the shared numeric/cap bounds.
func (spec rgwAccountUserSpec) validate() error {
	if strings.TrimSpace(spec.UID) == "" {
		return fmt.Errorf("document %d: RGWAccountUser requires a non-empty spec.uid", spec.docIndex)
	}
	if strings.TrimSpace(spec.DisplayName) == "" {
		return fmt.Errorf("document %d: RGWAccountUser %q requires a non-empty spec.display_name", spec.docIndex, spec.UID)
	}
	if !iamNamePattern.MatchString(spec.DisplayName) {
		return fmt.Errorf("document %d: RGWAccountUser %q has invalid spec.display_name %q: Ceph IAM account users cannot contain spaces or characters outside [A-Za-z0-9_+=,.@-]", spec.docIndex, spec.UID, spec.DisplayName)
	}
	if strings.TrimSpace(spec.AccountID) == "" {
		return fmt.Errorf("document %d: RGWAccountUser %q requires spec.account_id", spec.docIndex, spec.UID)
	}
	if !accountIDPattern.MatchString(spec.AccountID) {
		return fmt.Errorf("document %d: RGWAccountUser %q has invalid spec.account_id %q (must match ^RGW[0-9]{17}$)", spec.docIndex, spec.UID, spec.AccountID)
	}
	return spec.base().validateBounds("RGWAccountUser")
}

// rgwBucketDocument is the strict decode target for a `kind: RGWBucket` document.
type rgwBucketDocument struct {
	Kind string        `yaml:"kind"`
	Spec rgwBucketSpec `yaml:"spec"`
}

// rgwBucketSpec is the declared desired state of a single S3 bucket. Owner is the UID of an
// RGWUser or RGWAccountUser (declared in this manifest or pre-existing on the cluster). Tenant,
// PlacementTarget and ServiceID are optional.
type rgwBucketSpec struct {
	Name            string `yaml:"name"`
	Owner           string `yaml:"owner"`
	Tenant          string `yaml:"tenant"`
	PlacementTarget string `yaml:"placement_target"`
	ServiceID       string `yaml:"service_id"`

	docIndex int `yaml:"-"`
}

// parseRGWBucket strictly decodes one RawResource into an rgwBucketSpec, rejecting unknown YAML
// fields so typos surface in pre-flight.
func parseRGWBucket(resource manifest.RawResource) (rgwBucketSpec, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(resource.RawYAML))
	decoder.KnownFields(true)

	var document rgwBucketDocument
	if err := decoder.Decode(&document); err != nil {
		return rgwBucketSpec{}, fmt.Errorf("document %d: invalid RGWBucket: %w", resource.DocIndex, err)
	}
	spec := document.Spec
	spec.docIndex = resource.DocIndex
	return spec, nil
}

// ref returns the admin-ops bucket reference, tenant-qualified as "tenant/name" when a tenant is
// set (how the Admin Ops API addresses a tenanted bucket) and the plain name otherwise.
func (spec rgwBucketSpec) ref() string {
	if spec.Tenant != "" {
		return spec.Tenant + "/" + spec.Name
	}
	return spec.Name
}

// validate checks a single RGWBucket spec in isolation: S3 name rules, required owner, tenant
// format, and placement-target formatting. Cross-resource checks (duplicates, owner consistency)
// live in the provider's Validate.
func (spec rgwBucketSpec) validate() error {
	if strings.TrimSpace(spec.Name) == "" {
		return fmt.Errorf("document %d: RGWBucket requires a non-empty spec.name", spec.docIndex)
	}
	if err := validateBucketName(spec.Name); err != nil {
		return fmt.Errorf("document %d: RGWBucket %q has invalid spec.name: %w", spec.docIndex, spec.Name, err)
	}
	if strings.TrimSpace(spec.Owner) == "" {
		return fmt.Errorf("document %d: RGWBucket %q requires a non-empty spec.owner", spec.docIndex, spec.Name)
	}
	if spec.Tenant != "" && tenantHasInvalidChars(spec.Tenant) {
		return fmt.Errorf("document %d: RGWBucket %q has invalid spec.tenant %q (no whitespace or $ / : separators)", spec.docIndex, spec.Name, spec.Tenant)
	}
	if spec.PlacementTarget != "" && strings.ContainsAny(spec.PlacementTarget, " \t\n\r") {
		return fmt.Errorf("document %d: RGWBucket %q has invalid spec.placement_target %q (no whitespace)", spec.docIndex, spec.Name, spec.PlacementTarget)
	}
	return nil
}
