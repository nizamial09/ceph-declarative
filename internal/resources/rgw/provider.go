package rgw

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/ceph/go-ceph/rgw/admin"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/resources"
)

// Kind is the standalone RGW user resource kind.
const Kind = "RGWUser"

// AccountKind is the RGW IAM account user resource kind (root and non-root users).
const AccountKind = "RGWAccountUser"

// AccountDefinitionKind is the RGW account resource kind (the account itself).
const AccountDefinitionKind = "RGWAccount"

// BucketKind is the S3 bucket resource kind.
const BucketKind = "RGWBucket"

// providerOrder places RGW provisioning deterministically among providers. It is spaced so
// future protocol providers (CephFS, RBD, ...) can be ordered before or after without renumber.
const providerOrder = 100

// adminClientFactory builds an Admin Ops API client for a resolved endpoint and credentials.
// It is a field on Provider so tests can inject a fake without a live RGW.
type adminClientFactory func(endpoint string, creds adminCredentials, httpClient admin.HTTPClient) (rgwAdminClient, error)

// Provider is the internal/resources.Provider for RADOS Gateway resources.
type Provider struct {
	// newAdminClient builds the Admin Ops API client; defaults to the real go-ceph client.
	newAdminClient adminClientFactory
	// newS3Creator builds the S3 bucket creator; defaults to the real AWS SDK v2 client.
	newS3Creator s3CreatorFactory
	// resolveZonegroup discovers the zonegroup api name for placement constraints; defaults to a
	// best-effort radosgw-admin query.
	resolveZonegroup zonegroupResolver
}

// New returns an RGW provider wired with the real Admin Ops API client, S3 bucket creator, and
// zonegroup resolver.
func New() *Provider {
	return &Provider{
		newAdminClient:   defaultAdminClientFactory,
		newS3Creator:     defaultS3CreatorFactory,
		resolveZonegroup: defaultZonegroupAPIName,
	}
}

// Name implements resources.Provider.
func (p *Provider) Name() string { return "rgw" }

// Order implements resources.Provider.
func (p *Provider) Order() int { return providerOrder }

// Kinds implements resources.Provider.
func (p *Provider) Kinds() []string {
	return []string{Kind, AccountKind, AccountDefinitionKind, BucketKind}
}

// claimedSpecs is the typed, parsed form of a provider's claimed documents.
type claimedSpecs struct {
	users        []rgwUserSpec
	accountUsers []rgwAccountUserSpec
	accounts     []rgwAccountSpec
	buckets      []rgwBucketSpec
}

// parseClaimed splits claimed documents into the three typed kinds by Kind.
func parseClaimed(claimed []manifest.RawResource) (claimedSpecs, error) {
	var parsed claimedSpecs
	for _, resource := range claimed {
		switch resource.Kind {
		case Kind:
			spec, err := parseRGWUser(resource)
			if err != nil {
				return claimedSpecs{}, err
			}
			parsed.users = append(parsed.users, spec)
		case AccountKind:
			spec, err := parseRGWAccountUser(resource)
			if err != nil {
				return claimedSpecs{}, err
			}
			parsed.accountUsers = append(parsed.accountUsers, spec)
		case AccountDefinitionKind:
			spec, err := parseRGWAccount(resource)
			if err != nil {
				return claimedSpecs{}, err
			}
			parsed.accounts = append(parsed.accounts, spec)
		case BucketKind:
			spec, err := parseRGWBucket(resource)
			if err != nil {
				return claimedSpecs{}, err
			}
			parsed.buckets = append(parsed.buckets, spec)
		default:
			return claimedSpecs{}, fmt.Errorf("document %d: rgw provider does not handle kind %q", resource.DocIndex, resource.Kind)
		}
	}
	return parsed, nil
}

// Validate parses and checks every claimed RGW document during pre-flight: strict schema,
// per-document validation, intra-kind uniqueness, and cross-resource account/account-user
// consistency.
func (p *Provider) Validate(claimed []manifest.RawResource, _ *manifest.ParsedManifest) error {
	parsed, err := parseClaimed(claimed)
	if err != nil {
		return err
	}
	if err := validateStandalone(parsed); err != nil {
		return err
	}
	if err := validateAccountUniqueness(parsed.accounts); err != nil {
		return err
	}
	if err := validateUserUniqueness(parsed.users, parsed.accountUsers); err != nil {
		return err
	}
	if err := validateBucketUniqueness(parsed.buckets); err != nil {
		return err
	}
	if err := validateCrossResource(parsed); err != nil {
		return err
	}
	return validateBucketOwners(parsed)
}

// validateStandalone runs each spec's isolated validation.
func validateStandalone(parsed claimedSpecs) error {
	for _, spec := range parsed.accounts {
		if err := spec.validate(); err != nil {
			return err
		}
	}
	for _, spec := range parsed.users {
		if err := spec.validate(); err != nil {
			return err
		}
	}
	for _, spec := range parsed.accountUsers {
		if err := spec.validate(); err != nil {
			return err
		}
	}
	for _, spec := range parsed.buckets {
		if err := spec.validate(); err != nil {
			return err
		}
	}
	return nil
}

// validateAccountUniqueness rejects duplicate account ids and duplicate (case-insensitive,
// cross-tenant) emails across RGWAccount documents.
func validateAccountUniqueness(accounts []rgwAccountSpec) error {
	seenID := make(map[string]int, len(accounts))
	seenEmail := make(map[string]int, len(accounts))
	for _, spec := range accounts {
		if firstDoc, exists := seenID[spec.ID]; exists {
			return fmt.Errorf("document %d: duplicate RGWAccount spec.id %q (first declared in document %d)", spec.docIndex, spec.ID, firstDoc)
		}
		seenID[spec.ID] = spec.docIndex

		if spec.Email != "" {
			emailKey := strings.ToLower(spec.Email)
			if firstDoc, exists := seenEmail[emailKey]; exists {
				return fmt.Errorf("document %d: duplicate RGWAccount spec.email %q (first declared in document %d); account emails must be globally unique", spec.docIndex, spec.Email, firstDoc)
			}
			seenEmail[emailKey] = spec.docIndex
		}
	}
	return nil
}

// validateUserUniqueness rejects duplicate (tenant, uid) across BOTH RGWUser and RGWAccountUser.
func validateUserUniqueness(users []rgwUserSpec, accountUsers []rgwAccountUserSpec) error {
	seen := make(map[userIdentity]int)
	for _, spec := range users {
		identity := userIdentity{uid: spec.UID} // standalone users are untenanted
		if firstDoc, exists := seen[identity]; exists {
			return fmt.Errorf("document %d: duplicate RGW user %s (first declared in document %d); uids must be unique per tenant across RGWUser and RGWAccountUser", spec.docIndex, identity, firstDoc)
		}
		seen[identity] = spec.docIndex
	}
	for _, spec := range accountUsers {
		identity := userIdentity{tenant: spec.Tenant, uid: spec.UID}
		if firstDoc, exists := seen[identity]; exists {
			return fmt.Errorf("document %d: duplicate RGW user %s (first declared in document %d); uids must be unique per tenant across RGWUser and RGWAccountUser", spec.docIndex, identity, firstDoc)
		}
		seen[identity] = spec.docIndex
	}
	return nil
}

// validateCrossResource enforces consistency between declared accounts and the account users
// that reference them: matching tenant and service_id, and the account's max_users capacity.
// Account users referencing an account not declared in the manifest are allowed (the account may
// pre-exist on the cluster; it is verified live during Apply).
func validateCrossResource(parsed claimedSpecs) error {
	accountsByID := make(map[string]rgwAccountSpec, len(parsed.accounts))
	for _, account := range parsed.accounts {
		accountsByID[account.ID] = account
	}

	usersPerAccount := make(map[string]int)
	for _, user := range parsed.accountUsers {
		account, declared := accountsByID[user.AccountID]
		if !declared {
			continue // pre-existing cluster account; verified live in Apply.
		}
		if user.Tenant != account.Tenant {
			return fmt.Errorf("document %d: RGWAccountUser %q has tenant %q but its account %s (document %d) has tenant %q; they must match", user.docIndex, user.UID, user.Tenant, account.ID, account.docIndex, account.Tenant)
		}
		if user.ServiceID != account.ServiceID {
			return fmt.Errorf("document %d: RGWAccountUser %q targets service_id %q but its account %s (document %d) targets %q; they must match", user.docIndex, user.UID, user.ServiceID, account.ID, account.docIndex, account.ServiceID)
		}
		usersPerAccount[user.AccountID]++
	}

	for _, account := range parsed.accounts {
		if account.MaxUsers == nil || *account.MaxUsers < 0 {
			continue
		}
		if declared := usersPerAccount[account.ID]; int64(declared) > *account.MaxUsers {
			return fmt.Errorf("document %d: RGWAccount %q declares max_users %d but the manifest declares %d RGWAccountUser(s) for it", account.docIndex, account.ID, *account.MaxUsers, declared)
		}
	}
	return nil
}

// bucketIdentity is the uniqueness key for an RGW bucket: its target service, tenant, and name.
type bucketIdentity struct {
	serviceID string
	tenant    string
	name      string
}

// validateBucketUniqueness rejects duplicate (service_id, tenant, name) across RGWBucket documents.
func validateBucketUniqueness(buckets []rgwBucketSpec) error {
	seen := make(map[bucketIdentity]int, len(buckets))
	for _, spec := range buckets {
		identity := bucketIdentity{serviceID: spec.ServiceID, tenant: spec.Tenant, name: spec.Name}
		if firstDoc, exists := seen[identity]; exists {
			return fmt.Errorf("document %d: duplicate RGWBucket spec.name %q (first declared in document %d); bucket names must be unique per tenant and service", spec.docIndex, spec.Name, firstDoc)
		}
		seen[identity] = spec.docIndex
	}
	return nil
}

// declaredOwner is the subset of a declared user (RGWUser or RGWAccountUser) that bucket
// cross-resource validation consults.
type declaredOwner struct {
	tenant     string
	serviceID  string
	maxBuckets *int
	docIndex   int
}

// validateBucketOwners enforces consistency between buckets and any owner declared in the same
// manifest: when spec.owner matches a declared RGWUser/RGWAccountUser, the bucket's tenant and
// service_id must match the owner's, and the number of buckets owned must not exceed the owner's
// max_buckets. Buckets whose owner is not declared are allowed (the user may pre-exist; it is
// verified live in Apply).
func validateBucketOwners(parsed claimedSpecs) error {
	ownersByUID := make(map[string][]declaredOwner)
	for _, user := range parsed.users {
		ownersByUID[user.UID] = append(ownersByUID[user.UID], declaredOwner{serviceID: user.ServiceID, maxBuckets: user.MaxBuckets, docIndex: user.docIndex})
	}
	for _, user := range parsed.accountUsers {
		ownersByUID[user.UID] = append(ownersByUID[user.UID], declaredOwner{tenant: user.Tenant, serviceID: user.ServiceID, maxBuckets: user.MaxBuckets, docIndex: user.docIndex})
	}

	type ownerKey struct {
		uid    string
		tenant string
	}
	bucketsPerOwner := make(map[ownerKey]int)
	limitsPerOwner := make(map[ownerKey]declaredOwner)

	for _, bucket := range parsed.buckets {
		candidates, declared := ownersByUID[bucket.Owner]
		if !declared {
			continue // owner may pre-exist on the cluster; verified live in Apply.
		}
		owner, matched := matchOwnerTenant(candidates, bucket.Tenant)
		if !matched {
			return fmt.Errorf("document %d: RGWBucket %q has tenant %q but its owner %q is declared with tenant %q (document %d); they must match", bucket.docIndex, bucket.Name, bucket.Tenant, bucket.Owner, candidates[0].tenant, candidates[0].docIndex)
		}
		if bucket.ServiceID != owner.serviceID {
			return fmt.Errorf("document %d: RGWBucket %q targets service_id %q but its owner %q (document %d) targets %q; they must match", bucket.docIndex, bucket.Name, bucket.ServiceID, bucket.Owner, owner.docIndex, owner.serviceID)
		}
		key := ownerKey{uid: bucket.Owner, tenant: bucket.Tenant}
		bucketsPerOwner[key]++
		limitsPerOwner[key] = owner
	}

	for key, count := range bucketsPerOwner {
		owner := limitsPerOwner[key]
		if owner.maxBuckets == nil || *owner.maxBuckets < 0 {
			continue
		}
		if count > *owner.maxBuckets {
			return fmt.Errorf("document %d: RGWBucket owner %q declares max_buckets %d but the manifest declares %d bucket(s) for it", owner.docIndex, key.uid, *owner.maxBuckets, count)
		}
	}
	return nil
}

// matchOwnerTenant returns the candidate owner whose tenant equals the bucket's tenant. When no
// candidate matches (the owner is declared only in other tenants), matched is false.
func matchOwnerTenant(candidates []declaredOwner, tenant string) (declaredOwner, bool) {
	for _, candidate := range candidates {
		if candidate.tenant == tenant {
			return candidate, true
		}
	}
	return declaredOwner{}, false
}

// userIdentity is the uniqueness key for an RGW user: the tenant (empty for standalone users)
// and the uid.
type userIdentity struct {
	tenant string
	uid    string
}

func (id userIdentity) String() string {
	if id.tenant == "" {
		return fmt.Sprintf("uid %q", id.uid)
	}
	return fmt.Sprintf("uid %q in tenant %q", id.uid, id.tenant)
}

// Apply bootstraps the cephdecl-admin credential (with accounts cap), then reconciles declared
// resources per endpoint in strict dependency order: accounts, then account users, then standalone
// users, then buckets (whose owners must already exist). A single Admin Ops client and
// account-verification cache is reused per endpoint. It emits a concise combined summary and never
// logs or persists key material.
func (p *Provider) Apply(ctx context.Context, env resources.Env, claimed []manifest.RawResource) error {
	commander, ok := env.ClusterClient.(clusterCommander)
	if !ok {
		return fmt.Errorf("rgw provider requires a cluster client supporting raw mgr/mon commands")
	}

	parsed, err := parseClaimed(claimed)
	if err != nil {
		return err
	}

	creds, err := bootstrapAdminCredentials(ctx, commander, env.Runner)
	if err != nil {
		return err
	}

	// Resolve the zonegroup api name once, only when a bucket requests a specific placement target
	// (the name composes the S3 LocationConstraint). Discovery is best-effort; "" falls back to the
	// bare placement target.
	zonegroupAPIName := ""
	if anyBucketHasPlacement(parsed.buckets) {
		zonegroupAPIName = p.resolveZonegroup(ctx, env.Runner)
	}

	var accountTally, accountUserTally, userTally, bucketTally reconcileTally
	for _, group := range groupByService(parsed) {
		endpoint, err := discoverRGWEndpoint(commander, group.serviceID)
		if err != nil {
			return err
		}
		client, err := p.newAdminClient(endpoint.url, creds, endpoint.httpClient)
		if err != nil {
			return err
		}
		verifier := newAccountVerifier(client)

		// 1. Accounts first, seeding the verifier so dependent users reuse them.
		for _, spec := range group.accounts {
			outcome, account, err := reconcileAccount(ctx, client, spec)
			if err != nil {
				return err
			}
			verifier.record(account)
			accountTally.record(outcome)
			reportOutcome(env.Reporter, outcome, "RGW account", spec.ID)
		}

		// 2. Account users next (accounts now exist / are verified).
		for _, spec := range group.accountUsers {
			outcome, err := reconcileAccountUser(ctx, client, spec, verifier)
			if err != nil {
				return err
			}
			accountUserTally.record(outcome)
			reportOutcome(env.Reporter, outcome, "RGW account user", spec.UID)
		}

		// 3. Standalone users next.
		for _, spec := range group.users {
			outcome, err := reconcileUser(ctx, client, spec)
			if err != nil {
				return err
			}
			userTally.record(outcome)
			reportOutcome(env.Reporter, outcome, "RGW user", spec.UID)
		}

		// 4. Buckets last (their owners now exist / are verified).
		bctx := bucketContext{
			admin:            client,
			newS3Creator:     p.newS3Creator,
			endpoint:         endpoint.url,
			httpClient:       endpoint.httpClient,
			adminCreds:       creds,
			zonegroupAPIName: zonegroupAPIName,
		}
		for _, spec := range group.buckets {
			outcome, err := reconcileBucket(ctx, bctx, spec)
			if err != nil {
				return err
			}
			bucketTally.record(outcome)
			reportOutcome(env.Reporter, outcome, "RGW bucket", spec.ref())
		}
	}

	env.Reporter.Event(reconcileSummary(
		summaryType{"RGW account", len(parsed.accounts), accountTally},
		summaryType{"RGW account user", len(parsed.accountUsers), accountUserTally},
		summaryType{"RGW user", len(parsed.users), userTally},
		summaryType{"RGW bucket", len(parsed.buckets), bucketTally},
	))
	return nil
}

// anyBucketHasPlacement reports whether at least one bucket requests a non-empty placement target,
// so zonegroup discovery only runs when a placement constraint will actually be sent.
func anyBucketHasPlacement(buckets []rgwBucketSpec) bool {
	for _, bucket := range buckets {
		if bucket.PlacementTarget != "" {
			return true
		}
	}
	return false
}

// reportOutcome emits a reporter event when a resource is created (an already-existing resource
// stays quiet; its count is reflected in the stage summary).
func reportOutcome(reporter interface {
	Event(string, ...slog.Attr)
}, outcome reconcileOutcome, kindLabel, id string) {
	if outcome == outcomeCreated {
		reporter.Event("created "+kindLabel, slog.String("id", id))
	}
}

// serviceGroup is the set of resources targeting one RGW service (serviceID "" = default/first
// running RGW).
type serviceGroup struct {
	serviceID    string
	accounts     []rgwAccountSpec
	accountUsers []rgwAccountUserSpec
	users        []rgwUserSpec
	buckets      []rgwBucketSpec
}

// groupByService buckets all three kinds by target service_id, preserving first-seen order
// within each bucket and deterministic group order (by serviceID).
func groupByService(parsed claimedSpecs) []serviceGroup {
	indexByID := make(map[string]int)
	var groups []serviceGroup
	ensure := func(serviceID string) *serviceGroup {
		idx, ok := indexByID[serviceID]
		if !ok {
			indexByID[serviceID] = len(groups)
			groups = append(groups, serviceGroup{serviceID: serviceID})
			idx = len(groups) - 1
		}
		return &groups[idx]
	}
	for _, spec := range parsed.accounts {
		group := ensure(spec.ServiceID)
		group.accounts = append(group.accounts, spec)
	}
	for _, spec := range parsed.accountUsers {
		group := ensure(spec.ServiceID)
		group.accountUsers = append(group.accountUsers, spec)
	}
	for _, spec := range parsed.users {
		group := ensure(spec.ServiceID)
		group.users = append(group.users, spec)
	}
	for _, spec := range parsed.buckets {
		group := ensure(spec.ServiceID)
		group.buckets = append(group.buckets, spec)
	}
	sort.SliceStable(groups, func(i, j int) bool {
		return groups[i].serviceID < groups[j].serviceID
	})
	return groups
}

// reconcileTally accumulates per-outcome counts for one resource type.
type reconcileTally struct {
	created, existing int
}

func (t *reconcileTally) record(outcome reconcileOutcome) {
	switch outcome {
	case outcomeCreated:
		t.created++
	case outcomeExists:
		t.existing++
	}
}

// summaryType is one resource type's contribution to the combined stage summary.
type summaryType struct {
	label string
	total int
	tally reconcileTally
}

// reconcileSummary renders a concise combined summary across resource types, omitting types with
// a zero total and prefixing with "reconciled", e.g.
// "reconciled 1 RGW account (1 created), 2 RGW account users (1 created, 1 already exists)".
func reconcileSummary(types ...summaryType) string {
	var segments []string
	for _, entry := range types {
		if entry.total == 0 {
			continue
		}
		noun := entry.label + "s"
		if entry.total == 1 {
			noun = entry.label
		}
		var outcomes []string
		if entry.tally.created > 0 {
			outcomes = append(outcomes, fmt.Sprintf("%d created", entry.tally.created))
		}
		if entry.tally.existing > 0 {
			outcomes = append(outcomes, fmt.Sprintf("%d already exists", entry.tally.existing))
		}
		segment := fmt.Sprintf("%d %s", entry.total, noun)
		if len(outcomes) > 0 {
			segment += " (" + strings.Join(outcomes, ", ") + ")"
		}
		segments = append(segments, segment)
	}
	if len(segments) == 0 {
		return "no RGW resources reconciled"
	}
	return "reconciled " + strings.Join(segments, ", ")
}
