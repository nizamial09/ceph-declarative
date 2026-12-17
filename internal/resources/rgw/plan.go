package rgw

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/ceph/go-ceph/rgw/admin"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/plan"
	"github.com/nizamial09/ceph-declarative/internal/resources"
)

// providerName is the stable provider identifier stamped onto every plan item.
const providerName = "rgw"

// errUnsupportedReadOnly marks a read-only cephdecl-admin lookup that could not complete because
// the mgr/rgw module path is unavailable. plan treats it as "cannot inspect read-only" (unknown)
// rather than mutating the cluster to find out.
var errUnsupportedReadOnly = errors.New("rgw admin module unavailable for read-only lookup")

// Plan classifies every declared RGW resource read-only for `cephdecl plan`, mirroring the strict
// create-if-absent behaviour of Apply. It NEVER creates cephdecl-admin, accounts, users, or
// buckets, and never attaches policies or mutates anything. Resources are reported in the same
// logical order Apply uses, refined to list account root users before non-root users:
// RGWAccount -> root RGWAccountUser -> non-root RGWAccountUser -> RGWUser -> RGWBucket, per service.
func (p *Provider) Plan(ctx context.Context, env resources.PlanEnv, claimed []manifest.RawResource) ([]plan.Item, error) {
	parsed, err := parseClaimed(claimed)
	if err != nil {
		return nil, err
	}

	// Day-0: no cluster yet. Project everything as a create without any cluster call.
	if !env.ClusterExists {
		return projectAll(parsed, plan.ActionCreate, "cluster not yet bootstrapped"), nil
	}

	commander, ok := env.CephClient.(clusterCommander)
	if !ok {
		return nil, fmt.Errorf("rgw provider requires a cluster client supporting raw mgr/mon commands")
	}

	var items []plan.Item
	for _, group := range groupByService(parsed) {
		groupItems, err := p.planGroup(ctx, commander, group)
		if err != nil {
			return nil, err
		}
		items = append(items, groupItems...)
	}
	return items, nil
}

// planGroup classifies one service group read-only.
func (p *Provider) planGroup(ctx context.Context, commander clusterCommander, group serviceGroup) ([]plan.Item, error) {
	// Is the target RGW service running yet? If no running daemon is found, everything this
	// group declares would be created once the service comes up.
	endpoint, err := discoverRGWEndpoint(commander, group.serviceID)
	if err != nil {
		return projectGroup(group, plan.ActionCreate, "RGW service not yet running"), nil
	}

	// Can we inspect the data plane read-only? We only ever LOOK UP cephdecl-admin; we never
	// create it. Without it (or without the read-only admin module path) we cannot query the
	// Admin Ops API, so the resources are reported as unknown rather than guessed or mutated.
	creds, found, err := lookupAdminCredentialsReadOnly(commander)
	if err != nil || !found {
		return projectGroup(group, plan.ActionUnknown, "cephdecl-admin not yet bootstrapped (read-only plan)"), nil
	}

	client, err := p.newAdminClient(endpoint.url, creds, endpoint.httpClient)
	if err != nil {
		return nil, err
	}
	return classifyGroup(ctx, client, group)
}

// classifyGroup issues read-only Get* lookups to classify each resource as create (absent) or
// noop (already exists, left untouched).
func classifyGroup(ctx context.Context, client rgwAdminClient, group serviceGroup) ([]plan.Item, error) {
	var items []plan.Item

	for _, spec := range group.accounts {
		action, reason, err := classifyAccount(ctx, client, spec)
		if err != nil {
			return nil, err
		}
		items = append(items, accountItem(spec, action, reason))
	}

	for _, spec := range rootFirst(group.accountUsers) {
		action, reason, err := classifyUser(ctx, client, admin.User{ID: spec.UID, Tenant: spec.Tenant}, "RGW account user", spec.UID)
		if err != nil {
			return nil, err
		}
		items = append(items, accountUserItem(spec, action, reason))
	}

	for _, spec := range group.users {
		action, reason, err := classifyUser(ctx, client, admin.User{ID: spec.UID}, "RGW user", spec.UID)
		if err != nil {
			return nil, err
		}
		items = append(items, userItem(spec, action, reason))
	}

	for _, spec := range group.buckets {
		action, reason, err := classifyBucket(ctx, client, spec)
		if err != nil {
			return nil, err
		}
		items = append(items, bucketItem(spec, action, reason))
	}

	return items, nil
}

func classifyAccount(ctx context.Context, client rgwAdminClient, spec rgwAccountSpec) (plan.Action, string, error) {
	_, err := client.GetAccount(ctx, spec.ID)
	switch {
	case err == nil:
		return plan.ActionNoop, "already exists (untouched)", nil
	case isAccountNotFound(err):
		return plan.ActionCreate, "not found", nil
	default:
		return "", "", fmt.Errorf("failed to query RGW account %q: %w", spec.ID, scrubError(err))
	}
}

func classifyUser(ctx context.Context, client rgwAdminClient, template admin.User, label, id string) (plan.Action, string, error) {
	_, err := client.GetUser(ctx, template)
	switch {
	case err == nil:
		return plan.ActionNoop, "already exists (untouched)", nil
	case errors.Is(err, admin.ErrNoSuchUser):
		return plan.ActionCreate, "not found", nil
	default:
		return "", "", fmt.Errorf("failed to query %s %q: %w", label, id, scrubError(err))
	}
}

func classifyBucket(ctx context.Context, client rgwAdminClient, spec rgwBucketSpec) (plan.Action, string, error) {
	_, err := client.GetBucketInfo(ctx, admin.Bucket{Bucket: spec.ref()})
	switch {
	case err == nil:
		return plan.ActionNoop, "already exists (untouched)", nil
	case isBucketNotFound(err):
		return plan.ActionCreate, "not found", nil
	default:
		return "", "", fmt.Errorf("failed to query RGW bucket %q: %w", spec.ref(), scrubError(err))
	}
}

// lookupAdminCredentialsReadOnly checks whether cephdecl-admin already exists and returns its
// key pair, using ONLY the read-only mgr/rgw `rgw admin user info` query. It never creates the
// user, never adds caps, and never enables a module. found is false when the user definitively
// does not exist; a non-nil error means the read-only path was unavailable.
func lookupAdminCredentialsReadOnly(commander clusterCommander) (adminCredentials, bool, error) {
	output, err := runRGWAdminViaMgr(commander, []string{"user", "info", "--uid", adminUID})
	switch {
	case err == nil:
		info, parseErr := parseUserInfo(output)
		if parseErr != nil {
			return adminCredentials{}, false, parseErr
		}
		creds, credErr := credentialsFromInfo(info)
		if credErr != nil {
			return adminCredentials{}, false, credErr
		}
		return creds, true, nil
	case isUserNotFound(err):
		return adminCredentials{}, false, nil
	case isUnsupportedCommand(err):
		return adminCredentials{}, false, errUnsupportedReadOnly
	default:
		return adminCredentials{}, false, errUnsupportedReadOnly
	}
}

// --- projection helpers (no cluster calls) ---

// projectAll projects every declared resource in dependency order with a single action/reason.
func projectAll(parsed claimedSpecs, action plan.Action, reason string) []plan.Item {
	var items []plan.Item
	for _, group := range groupByService(parsed) {
		items = append(items, projectGroup(group, action, reason)...)
	}
	return items
}

// projectGroup projects one service group's resources in dependency order with a single
// action/reason.
func projectGroup(group serviceGroup, action plan.Action, reason string) []plan.Item {
	var items []plan.Item
	for _, spec := range group.accounts {
		items = append(items, accountItem(spec, action, reason))
	}
	for _, spec := range rootFirst(group.accountUsers) {
		items = append(items, accountUserItem(spec, action, reason))
	}
	for _, spec := range group.users {
		items = append(items, userItem(spec, action, reason))
	}
	for _, spec := range group.buckets {
		items = append(items, bucketItem(spec, action, reason))
	}
	return items
}

// rootFirst returns the account users with account-root users first, preserving declared order
// within each partition, so plan lists a root user before the non-root users that depend on it.
func rootFirst(users []rgwAccountUserSpec) []rgwAccountUserSpec {
	ordered := make([]rgwAccountUserSpec, len(users))
	copy(ordered, users)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].AccountRoot && !ordered[j].AccountRoot
	})
	return ordered
}

// --- item builders ---

func accountItem(spec rgwAccountSpec, action plan.Action, reason string) plan.Item {
	return newItem(AccountDefinitionKind, spec.ID, action, reason, spec.docIndex, spec.sourceFile, accountDetails(spec))
}

func accountUserItem(spec rgwAccountUserSpec, action plan.Action, reason string) plan.Item {
	return newItem(AccountKind, accountUserName(spec), action, reason, spec.docIndex, spec.sourceFile, accountUserDetails(spec))
}

func userItem(spec rgwUserSpec, action plan.Action, reason string) plan.Item {
	return newItem(Kind, spec.UID, action, reason, spec.docIndex, spec.sourceFile, nil)
}

func bucketItem(spec rgwBucketSpec, action plan.Action, reason string) plan.Item {
	return newItem(BucketKind, spec.ref(), action, reason, spec.docIndex, spec.sourceFile, bucketDetails(spec))
}

// newItem builds a plan item, suppressing declared-config details for a noop (an existing
// resource is left untouched, so advertising its desired config would be misleading).
func newItem(kind, name string, action plan.Action, reason string, docIndex int, sourceFile string, details []string) plan.Item {
	if action == plan.ActionNoop {
		details = nil
	}
	return plan.Item{
		Stage:      plan.StageResources,
		Provider:   providerName,
		Kind:       kind,
		Name:       name,
		Action:     action,
		Reason:     reason,
		DocIndex:   docIndex,
		SourceFile: sourceFile,
		Details:    details,
	}
}

// accountUserName renders a stable, tenant-qualified identifier for display.
func accountUserName(spec rgwAccountUserSpec) string {
	return tenantQualifiedUID(spec.UID, spec.Tenant)
}

// --- non-secret detail helpers ---

func accountDetails(spec rgwAccountSpec) []string {
	var details []string
	if spec.Name != "" {
		details = append(details, "name="+spec.Name)
	}
	if spec.Tenant != "" {
		details = append(details, "tenant="+spec.Tenant)
	}
	return details
}

func accountUserDetails(spec rgwAccountUserSpec) []string {
	details := []string{"account_id=" + spec.AccountID}
	if spec.AccountRoot {
		details = append(details, "account_root=true")
	}
	return details
}

func bucketDetails(spec rgwBucketSpec) []string {
	details := []string{"owner=" + spec.Owner}
	if spec.Versioning != "" {
		details = append(details, "versioning="+spec.Versioning)
	}
	if spec.hasObjectLock() {
		if spec.hasDefaultRetention() {
			details = append(details, fmt.Sprintf("object_lock=%s (%s)", spec.ObjectLock.Mode, retentionPeriod(spec.ObjectLock)))
		} else {
			details = append(details, "object_lock=enabled")
		}
	}
	if spec.Quota != nil {
		details = append(details, "quota="+quotaSummary(spec.Quota))
	}
	return details
}

// retentionPeriod renders the default Object Lock retention window (e.g. "30d" or "1y"). Only
// called when a default retention rule is declared, so exactly one period is set.
func retentionPeriod(lock *objectLockSpec) string {
	if lock.RetentionDays != nil {
		return fmt.Sprintf("%dd", *lock.RetentionDays)
	}
	if lock.RetentionYears != nil {
		return fmt.Sprintf("%dy", *lock.RetentionYears)
	}
	return ""
}

// quotaSummary renders the declared quota limits concisely without interpreting byte sizes.
func quotaSummary(quota *bucketQuotaSpec) string {
	var parts []string
	if quota.MaxSize != nil {
		parts = append(parts, "max_size="+quota.MaxSize.raw)
	}
	if quota.MaxObjects != nil {
		parts = append(parts, fmt.Sprintf("max_objects=%d", *quota.MaxObjects))
	}
	return strings.Join(parts, ",")
}
