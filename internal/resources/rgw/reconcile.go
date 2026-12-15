package rgw

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ceph/go-ceph/rgw/admin"
)

// reconcileOutcome is the per-resource result of reconciliation. v1 is create-if-absent only:
// a resource is either created or left untouched because it already exists. In-place updates and
// deletions are deferred to a future version (see design/01-philosophy-and-scope.md).
type reconcileOutcome int

const (
	outcomeExists reconcileOutcome = iota
	outcomeCreated
)

// transientRetryAttempts bounds how many times a connection-level failure (RGW just started,
// connection refused / EOF) is retried before giving up.
const transientRetryAttempts = 5

// transientRetryDelay is the fixed backoff between transient retries.
const transientRetryDelay = 2 * time.Second

// reconcileUser creates one standalone RGW user if it does not already exist. If the user is
// present it is left untouched (create-if-absent), so re-running apply is idempotent.
func reconcileUser(ctx context.Context, client rgwAdminClient, spec rgwUserSpec) (reconcileOutcome, error) {
	_, err := getUserWithRetry(ctx, client, admin.User{ID: spec.UID})
	if err == nil {
		return outcomeExists, nil
	}
	if !errors.Is(err, admin.ErrNoSuchUser) {
		return outcomeExists, fmt.Errorf("failed to query RGW user %q: %w", spec.UID, scrubError(err))
	}
	if _, createErr := client.CreateUser(ctx, spec.toCreateUser()); createErr != nil {
		return outcomeExists, fmt.Errorf("failed to create RGW user %q: %w", spec.UID, scrubError(createErr))
	}
	return outcomeCreated, nil
}

// getUserWithRetry calls GetUser for the given template (ID, and Tenant for account users),
// retrying only on transient connection errors (not on a definitive ErrNoSuchUser, which must
// surface immediately so the user is created).
func getUserWithRetry(ctx context.Context, client rgwAdminClient, template admin.User) (admin.User, error) {
	var lastErr error
	for attempt := 0; attempt < transientRetryAttempts; attempt++ {
		user, err := client.GetUser(ctx, template)
		if err == nil || !isTransientConnectionError(err) {
			return user, err
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return admin.User{}, ctx.Err()
		case <-time.After(transientRetryDelay):
		}
	}
	return admin.User{}, lastErr
}

// toCreateUser builds the admin.User for a fresh create, honoring GenerateKey (default true
// unless explicitly false) and all declared optional fields.
func (spec rgwUserSpec) toCreateUser() admin.User {
	generateKey := true
	if spec.GenerateKey != nil {
		generateKey = *spec.GenerateKey
	}
	user := admin.User{
		ID:          spec.UID,
		DisplayName: spec.DisplayName,
		Email:       spec.Email,
		GenerateKey: &generateKey,
	}
	if spec.MaxBuckets != nil {
		user.MaxBuckets = intPointer(*spec.MaxBuckets)
	}
	if spec.Suspended != nil {
		user.Suspended = intPointer(boolToInt(*spec.Suspended))
	}
	if spec.Caps != "" {
		user.UserCaps = spec.Caps
	}
	return user
}

// isTransientConnectionError reports whether err looks like a transient network failure worth
// retrying (connection refused / reset, EOF, timeout) rather than a definitive API response.
func isTransientConnectionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	text := strings.ToLower(err.Error())
	for _, needle := range []string{
		"connection refused",
		"connection reset",
		"eof",
		"timeout",
		"no route to host",
		"i/o timeout",
	} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// accountVerifier verifies (once per account id, per endpoint) that an RGW account exists and
// that its tenant matches what each account user declares, before a new account user is created.
// Accounts reconciled earlier in the same run are pre-seeded via record() so no redundant
// GetAccount is issued; externally pre-existing accounts are fetched lazily and cached for the
// lifetime of one Apply.
type accountVerifier struct {
	client   rgwAdminClient
	accounts map[string]admin.Account // accountID -> known account
}

func newAccountVerifier(client rgwAdminClient) *accountVerifier {
	return &accountVerifier{client: client, accounts: make(map[string]admin.Account)}
}

// record caches an account reconciled earlier in this run so account-user reconciliation reuses
// it without a redundant GetAccount call.
func (v *accountVerifier) record(account admin.Account) {
	v.accounts[account.ID] = account
}

// verify ensures the account exists and its tenant equals the declared tenant.
func (v *accountVerifier) verify(ctx context.Context, accountID, tenant string) error {
	account, cached := v.accounts[accountID]
	if !cached {
		fetched, err := v.client.GetAccount(ctx, accountID)
		if err != nil {
			return fmt.Errorf("RGW account %q not found or not accessible (create it before declaring account users): %w", accountID, scrubError(err))
		}
		account = fetched
		v.accounts[accountID] = account
	}
	if account.Tenant != tenant {
		return fmt.Errorf("RGW account %q belongs to tenant %q but spec.tenant is %q; they must match", accountID, account.Tenant, tenant)
	}
	return nil
}

// reconcileAccountUser creates one RGW IAM account user if it does not already exist. An existing
// user is left untouched (create-if-absent). When creating, the target account's existence and
// tenant are verified first, and the user is bound to the account with explicit root status.
// Existing keys are never rotated.
func reconcileAccountUser(ctx context.Context, client rgwAdminClient, spec rgwAccountUserSpec, verifier *accountVerifier) (reconcileOutcome, error) {
	_, err := getUserWithRetry(ctx, client, admin.User{ID: spec.UID, Tenant: spec.Tenant})
	if err == nil {
		return outcomeExists, nil
	}
	if !errors.Is(err, admin.ErrNoSuchUser) {
		return outcomeExists, fmt.Errorf("failed to query RGW account user %q: %w", spec.UID, scrubError(err))
	}

	// The user does not exist: verify the target account before creating.
	if verifyErr := verifier.verify(ctx, spec.AccountID, spec.Tenant); verifyErr != nil {
		return outcomeExists, verifyErr
	}

	user := spec.base().toCreateUser()
	user.Tenant = spec.Tenant
	user.AccountID = spec.AccountID
	user.AccountRoot = boolPointer(spec.AccountRoot)
	if _, createErr := client.CreateUser(ctx, user); createErr != nil {
		return outcomeExists, fmt.Errorf("failed to create RGW account user %q in account %s: %w", spec.UID, spec.AccountID, scrubError(createErr))
	}
	return outcomeCreated, nil
}

// reconcileAccount creates one RGW account if it does not already exist. An existing account is
// left untouched (create-if-absent) and returned so the caller can seed the per-endpoint verifier
// cache.
func reconcileAccount(ctx context.Context, client rgwAdminClient, spec rgwAccountSpec) (reconcileOutcome, admin.Account, error) {
	existing, err := client.GetAccount(ctx, spec.ID)
	if err == nil {
		return outcomeExists, existing, nil
	}
	if !isAccountNotFound(err) {
		return outcomeExists, admin.Account{}, fmt.Errorf("failed to query RGW account %q: %w", spec.ID, scrubError(err))
	}
	created, createErr := client.CreateAccount(ctx, spec.toCreateAccount())
	if createErr != nil {
		return outcomeExists, admin.Account{}, fmt.Errorf("failed to create RGW account %q: %w", spec.ID, scrubError(createErr))
	}
	return outcomeCreated, created, nil
}

// isAccountNotFound reports whether err indicates the queried RGW account does not exist, so the
// caller should create it. go-ceph exposes no dedicated account-not-found sentinel: a live RGW
// returns NoSuchKey for a missing account (observed on Squid/Reef), so we match that sentinel
// via errors.Is and keep code/message text fallbacks for other versions.
func isAccountNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, admin.ErrNoSuchKey) {
		return true
	}
	text := strings.ToLower(err.Error())
	for _, needle := range []string{
		"nosuchaccount",
		"no such account",
		"nosuchentity",
		"nosuchkey",
		"account not found",
	} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// bucketContext carries the per-endpoint collaborators bucket reconciliation needs: the Admin Ops
// client (existence + link), the S3 creator factory, the resolved endpoint and HTTP client, the
// in-memory cephdecl-admin credentials (used to create buckets for keyless owners), and the
// discovered zonegroup api name for placement constraints.
type bucketContext struct {
	admin            rgwAdminClient
	newS3Creator     s3CreatorFactory
	endpoint         string
	httpClient       *http.Client
	adminCreds       adminCredentials
	zonegroupAPIName string
}

// reconcileBucket creates one S3 bucket if it does not already exist (create-if-absent). An existing
// bucket is left completely untouched: no ACL, placement, versioning, Object Lock, ownership, or
// quota changes. When creating, the owner must exist; a bucket owned by a user with S3 keys is
// created and configured directly with those keys, while a keyless owner's bucket is created and
// configured with the cephdecl-admin credentials and then linked to the owner. After configuration,
// an optional per-bucket quota is applied via the Admin Ops API against the bucket's live owner. Key
// material is held only in memory and never logged.
func reconcileBucket(ctx context.Context, bctx bucketContext, spec rgwBucketSpec) (reconcileOutcome, error) {
	_, err := bctx.admin.GetBucketInfo(ctx, admin.Bucket{Bucket: spec.ref()})
	if err == nil {
		return outcomeExists, nil
	}
	if !isBucketNotFound(err) {
		return outcomeExists, fmt.Errorf("failed to query RGW bucket %q: %w", spec.ref(), scrubError(err))
	}

	owner, err := getUserWithRetry(ctx, bctx.admin, admin.User{ID: spec.Owner, Tenant: spec.Tenant})
	if err != nil {
		if errors.Is(err, admin.ErrNoSuchUser) {
			return outcomeExists, fmt.Errorf("RGW bucket %q owner %q does not exist in tenant %q (declare the user or create it before the bucket)", spec.ref(), spec.Owner, spec.Tenant)
		}
		return outcomeExists, fmt.Errorf("failed to verify owner %q for RGW bucket %q: %w", spec.Owner, spec.ref(), scrubError(err))
	}

	keyless := len(owner.Keys) == 0
	accessKey, secretKey := bctx.adminCreds.accessKey, bctx.adminCreds.secretKey
	if !keyless {
		accessKey, secretKey = owner.Keys[0].AccessKey, owner.Keys[0].SecretKey
	}
	creator := bctx.newS3Creator(bctx.endpoint, accessKey, secretKey, bctx.httpClient)

	// 1. Create the bucket (enabling Object Lock at creation when requested).
	locationConstraint := bucketLocationConstraint(bctx.zonegroupAPIName, spec.PlacementTarget)
	if createErr := creator.CreateBucket(ctx, spec.Name, locationConstraint, spec.hasObjectLock()); createErr != nil {
		return outcomeExists, fmt.Errorf("failed to create RGW bucket %q: %w", spec.ref(), scrubError(createErr))
	}

	// 2. Apply the default Object Lock retention rule, using the same client that created the bucket
	// (so a keyless owner's bucket is configured before ownership transfer).
	if spec.hasDefaultRetention() {
		if lockErr := creator.PutObjectLockConfiguration(ctx, spec.Name, spec.objectLockConfig()); lockErr != nil {
			return outcomeExists, fmt.Errorf("created RGW bucket %q but failed to set Object Lock configuration: %w", spec.ref(), scrubError(lockErr))
		}
	}

	// 3. Apply versioning. Enabling Object Lock already enables versioning, so a redundant
	// "Enabled" is skipped; any explicit state is otherwise applied with the same client.
	if spec.Versioning != "" && !(spec.hasObjectLock() && spec.Versioning == "Enabled") {
		if verErr := creator.PutBucketVersioning(ctx, spec.Name, spec.Versioning); verErr != nil {
			return outcomeExists, fmt.Errorf("created RGW bucket %q but failed to set versioning: %w", spec.ref(), scrubError(verErr))
		}
	}

	// 4. Transfer ownership for a keyless owner. The bucket was created in the admin's (empty)
	// tenant, so it is read back and linked by its plain name.
	if keyless {
		info, infoErr := bctx.admin.GetBucketInfo(ctx, admin.Bucket{Bucket: spec.Name})
		if infoErr != nil {
			return outcomeExists, fmt.Errorf("created RGW bucket %q but failed to read it back for ownership linking: %w", spec.ref(), scrubError(infoErr))
		}
		link := admin.BucketLinkInput{
			Bucket:   spec.Name,
			BucketID: info.ID,
			UID:      tenantQualifiedUID(spec.Owner, spec.Tenant),
		}
		if linkErr := bctx.admin.LinkBucket(ctx, link); linkErr != nil {
			return outcomeExists, fmt.Errorf("created RGW bucket %q but failed to link it to owner %q: %w", spec.ref(), spec.Owner, scrubError(linkErr))
		}
	}

	// 5. Apply the per-bucket quota via the Admin Ops API against the bucket's live owner (which, for
	// an account-owned bucket, is the account id rather than the user uid).
	if spec.Quota != nil {
		if quotaErr := applyBucketQuota(ctx, bctx.admin, spec); quotaErr != nil {
			return outcomeExists, quotaErr
		}
	}
	return outcomeCreated, nil
}

// applyBucketQuota reads the bucket's live owner and sets its per-bucket quota through cephdecl-admin.
func applyBucketQuota(ctx context.Context, client rgwAdminClient, spec rgwBucketSpec) error {
	info, err := client.GetBucketInfo(ctx, admin.Bucket{Bucket: spec.ref()})
	if err != nil {
		return fmt.Errorf("created RGW bucket %q but failed to read its owner for quota: %w", spec.ref(), scrubError(err))
	}
	quota := admin.QuotaSpec{
		UID:     info.Owner,
		Bucket:  spec.Name,
		Enabled: boolPointer(true),
	}
	if maxSize, set, sizeErr := spec.Quota.maxSizeBytes(); sizeErr != nil {
		return fmt.Errorf("RGW bucket %q has invalid quota.max_size: %w", spec.ref(), sizeErr)
	} else if set {
		quota.MaxSize = int64Pointer(maxSize)
	}
	if spec.Quota.MaxObjects != nil {
		quota.MaxObjects = int64Pointer(*spec.Quota.MaxObjects)
	}
	if quotaErr := client.SetIndividualBucketQuota(ctx, quota); quotaErr != nil {
		return fmt.Errorf("created RGW bucket %q but failed to set quota: %w", spec.ref(), scrubError(quotaErr))
	}
	return nil
}

// isBucketNotFound reports whether err indicates the queried bucket does not exist, so the caller
// should create it. go-ceph exposes admin.ErrNoSuchBucket; some RGW versions return NoSuchKey for a
// missing bucket, so that sentinel and text fallbacks are matched too.
func isBucketNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, admin.ErrNoSuchBucket) || errors.Is(err, admin.ErrNoSuchKey) {
		return true
	}
	text := strings.ToLower(err.Error())
	for _, needle := range []string{
		"nosuchbucket",
		"no such bucket",
		"nosuchkey",
		"bucket not found",
	} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// tenantQualifiedUID renders a user id for admin-ops calls that cross tenants: "tenant$uid" when a
// tenant is set, the bare uid otherwise.
func tenantQualifiedUID(uid, tenant string) string {
	if tenant != "" {
		return tenant + "$" + uid
	}
	return uid
}

func intPointer(value int) *int { return &value }

func int32Pointer(value int32) *int32 { return &value }

func boolPointer(value bool) *bool { return &value }

func int64Pointer(value int64) *int64 { return &value }

// toCreateAccount builds the admin.Account for a fresh account create, including every declared
// field. Nil limits are left unset so RGW applies its defaults.
func (spec rgwAccountSpec) toCreateAccount() admin.Account {
	account := admin.Account{
		ID:     spec.ID,
		Name:   spec.Name,
		Email:  spec.Email,
		Tenant: spec.Tenant,
	}
	if spec.MaxUsers != nil {
		account.MaxUsers = int64Pointer(*spec.MaxUsers)
	}
	if spec.MaxRoles != nil {
		account.MaxRoles = int64Pointer(*spec.MaxRoles)
	}
	if spec.MaxGroups != nil {
		account.MaxGroups = int64Pointer(*spec.MaxGroups)
	}
	if spec.MaxBuckets != nil {
		account.MaxBuckets = int64Pointer(*spec.MaxBuckets)
	}
	if spec.MaxAccessKeys != nil {
		account.MaxAccessKeys = int64Pointer(*spec.MaxAccessKeys)
	}
	return account
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
