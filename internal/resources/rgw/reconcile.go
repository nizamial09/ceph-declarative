package rgw

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ceph/go-ceph/rgw/admin"
)

// reconcileOutcome is the per-user result of a reconciliation, used to tally the stage summary.
type reconcileOutcome int

const (
	outcomeUnchanged reconcileOutcome = iota
	outcomeCreated
	outcomeUpdated
)

// transientRetryAttempts bounds how many times a connection-level failure (RGW just started,
// connection refused / EOF) is retried before giving up.
const transientRetryAttempts = 5

// transientRetryDelay is the fixed backoff between transient retries.
const transientRetryDelay = 2 * time.Second

// reconcileUser brings one RGW user to its declared state idempotently: create when absent,
// modify only on real drift of mutable fields, add declared caps only when missing. Existing
// keys are never regenerated or rotated.
func reconcileUser(ctx context.Context, client rgwAdminClient, spec rgwUserSpec) (reconcileOutcome, error) {
	existing, err := getUserWithRetry(ctx, client, admin.User{ID: spec.UID})
	if err != nil {
		if errors.Is(err, admin.ErrNoSuchUser) {
			if _, createErr := client.CreateUser(ctx, spec.toCreateUser()); createErr != nil {
				return outcomeUnchanged, fmt.Errorf("failed to create RGW user %q: %w", spec.UID, scrubError(createErr))
			}
			return outcomeCreated, nil
		}
		return outcomeUnchanged, fmt.Errorf("failed to query RGW user %q: %w", spec.UID, scrubError(err))
	}

	changed := false
	if modified, differs := spec.driftFrom(existing); differs {
		if _, err := client.ModifyUser(ctx, modified); err != nil {
			return outcomeUnchanged, fmt.Errorf("failed to update RGW user %q: %w", spec.UID, scrubError(err))
		}
		changed = true
	}

	if missing := spec.missingCaps(existing.Caps); missing != "" {
		if _, err := client.AddUserCap(ctx, spec.UID, missing); err != nil {
			return outcomeUnchanged, fmt.Errorf("failed to add caps to RGW user %q: %w", spec.UID, scrubError(err))
		}
		changed = true
	}

	if changed {
		return outcomeUpdated, nil
	}
	return outcomeUnchanged, nil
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

// driftFrom computes the admin.User to send to ModifyUser and whether any declared mutable
// field (display name, email, max buckets, suspended) differs from the live user. Keys are
// never touched. Caps are reconciled separately via AddUserCap.
func (spec rgwUserSpec) driftFrom(existing admin.User) (admin.User, bool) {
	modified := admin.User{ID: spec.UID}
	differs := false

	if spec.DisplayName != "" && spec.DisplayName != existing.DisplayName {
		differs = true
	}
	modified.DisplayName = spec.DisplayName

	if spec.Email != "" && spec.Email != existing.Email {
		differs = true
		modified.Email = spec.Email
	}

	if spec.MaxBuckets != nil && !intPointerEquals(existing.MaxBuckets, *spec.MaxBuckets) {
		differs = true
		modified.MaxBuckets = intPointer(*spec.MaxBuckets)
	}

	if spec.Suspended != nil {
		want := boolToInt(*spec.Suspended)
		if !intPointerEquals(existing.Suspended, want) {
			differs = true
			modified.Suspended = intPointer(want)
		}
	}

	return modified, differs
}

// missingCaps returns the subset of declared caps ("type=perm;...") not already satisfied by
// the existing user, or "" when all declared caps are present. A declared cap is satisfied
// when the user has a cap of the same type whose perm equals the declared perm or is "*".
func (spec rgwUserSpec) missingCaps(existing []admin.UserCapSpec) string {
	if spec.Caps == "" {
		return ""
	}
	declared, err := parseCaps(spec.Caps)
	if err != nil {
		return "" // Validate already rejected malformed caps; be safe at apply time.
	}
	var missing []string
	for _, want := range declared {
		if !capSatisfied(want, existing) {
			missing = append(missing, want.capType+"="+want.perm)
		}
	}
	return strings.Join(missing, ";")
}

func capSatisfied(want capPair, existing []admin.UserCapSpec) bool {
	for _, have := range existing {
		if have.Type != want.capType {
			continue
		}
		if have.Perm == want.perm || strings.TrimSpace(have.Perm) == "*" {
			return true
		}
	}
	return false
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
// that its tenant matches what each account user declares. Accounts reconciled earlier in the
// same run are pre-seeded via record() so no redundant GetAccount is issued; externally
// pre-existing accounts are fetched lazily and cached for the lifetime of one Apply.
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

// reconcileAccountUser brings one RGW IAM account user to its declared state idempotently. It
// first verifies the target account, then creates the user bound to the account (with explicit
// root status) when absent, or reconciles mutable drift and account adoption when present. A
// user already bound to a different account is a hard error (Ceph forbids moving accounts), and
// existing keys are never rotated.
func reconcileAccountUser(ctx context.Context, client rgwAdminClient, spec rgwAccountUserSpec, verifier *accountVerifier) (reconcileOutcome, error) {
	if err := verifier.verify(ctx, spec.AccountID, spec.Tenant); err != nil {
		return outcomeUnchanged, err
	}

	base := spec.base()
	existing, err := getUserWithRetry(ctx, client, admin.User{ID: spec.UID, Tenant: spec.Tenant})
	if err != nil {
		if errors.Is(err, admin.ErrNoSuchUser) {
			user := base.toCreateUser()
			user.Tenant = spec.Tenant
			user.AccountID = spec.AccountID
			user.AccountRoot = boolPointer(spec.AccountRoot)
			if _, createErr := client.CreateUser(ctx, user); createErr != nil {
				return outcomeUnchanged, fmt.Errorf("failed to create RGW account user %q in account %s: %w", spec.UID, spec.AccountID, scrubError(createErr))
			}
			return outcomeCreated, nil
		}
		return outcomeUnchanged, fmt.Errorf("failed to query RGW account user %q: %w", spec.UID, scrubError(err))
	}

	// A user may never move between accounts.
	if existing.AccountID != "" && existing.AccountID != spec.AccountID {
		return outcomeUnchanged, fmt.Errorf("RGW user %q already belongs to account %s and cannot be moved to account %s: Ceph does not support changing a user's account", spec.UID, existing.AccountID, spec.AccountID)
	}

	modified, differs := base.driftFrom(existing)
	modified.Tenant = spec.Tenant

	switch {
	case existing.AccountID == "":
		// Adopt the standalone user into the declared account, setting root status.
		modified.AccountID = spec.AccountID
		modified.AccountRoot = boolPointer(spec.AccountRoot)
		differs = true
	case existing.AccountRoot != nil && *existing.AccountRoot != spec.AccountRoot:
		// Root-status drift is only detectable when the API response populates AccountRoot.
		// go-ceph's GetUser does not in the pinned version (no json tag), so this branch is a
		// forward-compatible guard rather than a per-run no-op risk; RGW rejects unsupported
		// transitions and that error is surfaced verbatim.
		modified.AccountRoot = boolPointer(spec.AccountRoot)
		differs = true
	}

	changed := false
	if differs {
		if _, err := client.ModifyUser(ctx, modified); err != nil {
			return outcomeUnchanged, fmt.Errorf("failed to update RGW account user %q: %w", spec.UID, scrubError(err))
		}
		changed = true
	}

	if missing := base.missingCaps(existing.Caps); missing != "" {
		if _, err := client.AddUserCap(ctx, tenantQualifiedUID(spec.Tenant, spec.UID), missing); err != nil {
			return outcomeUnchanged, fmt.Errorf("failed to add caps to RGW account user %q: %w", spec.UID, scrubError(err))
		}
		changed = true
	}

	if changed {
		return outcomeUpdated, nil
	}
	return outcomeUnchanged, nil
}

// reconcileAccount brings one RGW account to its declared state idempotently: create when
// absent, modify only on real drift of mutable fields (name, email, non-nil limits), and never
// change an existing account's tenant (immutable). It returns the reconciled account so the
// caller can seed the per-endpoint verifier cache.
func reconcileAccount(ctx context.Context, client rgwAdminClient, spec rgwAccountSpec) (reconcileOutcome, admin.Account, error) {
	existing, err := client.GetAccount(ctx, spec.ID)
	if err != nil {
		if isAccountNotFound(err) {
			created, createErr := client.CreateAccount(ctx, spec.toCreateAccount())
			if createErr != nil {
				return outcomeUnchanged, admin.Account{}, fmt.Errorf("failed to create RGW account %q: %w", spec.ID, scrubError(createErr))
			}
			return outcomeCreated, created, nil
		}
		return outcomeUnchanged, admin.Account{}, fmt.Errorf("failed to query RGW account %q: %w", spec.ID, scrubError(err))
	}

	// Tenant is immutable once an account exists.
	if spec.Tenant != existing.Tenant {
		return outcomeUnchanged, admin.Account{}, fmt.Errorf("RGW account %q has tenant %q and its tenant cannot be changed to %q", spec.ID, existing.Tenant, spec.Tenant)
	}

	modified, differs := spec.driftFrom(existing)
	if differs {
		updated, err := client.ModifyAccount(ctx, modified)
		if err != nil {
			return outcomeUnchanged, admin.Account{}, fmt.Errorf("failed to update RGW account %q: %w", spec.ID, scrubError(err))
		}
		return outcomeUpdated, updated, nil
	}
	return outcomeUnchanged, existing, nil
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

// tenantQualifiedUID renders the uid the Admin Ops API expects for a (possibly tenanted) user
// where no separate tenant parameter is accepted (e.g. AddUserCap): "tenant$uid", or just uid
// when untenanted.
func tenantQualifiedUID(tenant, uid string) string {
	if tenant == "" {
		return uid
	}
	return tenant + "$" + uid
}

func intPointer(value int) *int { return &value }

func boolPointer(value bool) *bool { return &value }

func int64Pointer(value int64) *int64 { return &value }

func int64PointerEquals(pointer *int64, value int64) bool {
	return pointer != nil && *pointer == value
}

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

// driftFrom computes the admin.Account to send to ModifyAccount and whether any declared mutable
// field (name, email, non-nil limits) differs from the live account. Tenant is immutable and is
// checked by the caller, not here.
func (spec rgwAccountSpec) driftFrom(existing admin.Account) (admin.Account, bool) {
	modified := admin.Account{ID: spec.ID}
	differs := false

	// Name is always required/declared; carry it and flag drift when it differs.
	modified.Name = spec.Name
	if spec.Name != existing.Name {
		differs = true
	}

	if spec.Email != "" && spec.Email != existing.Email {
		differs = true
		modified.Email = spec.Email
	}

	for _, pair := range []struct {
		want     *int64
		existing *int64
		set      func(*int64)
	}{
		{spec.MaxUsers, existing.MaxUsers, func(v *int64) { modified.MaxUsers = v }},
		{spec.MaxRoles, existing.MaxRoles, func(v *int64) { modified.MaxRoles = v }},
		{spec.MaxGroups, existing.MaxGroups, func(v *int64) { modified.MaxGroups = v }},
		{spec.MaxBuckets, existing.MaxBuckets, func(v *int64) { modified.MaxBuckets = v }},
		{spec.MaxAccessKeys, existing.MaxAccessKeys, func(v *int64) { modified.MaxAccessKeys = v }},
	} {
		if pair.want != nil && !int64PointerEquals(pair.existing, *pair.want) {
			differs = true
			pair.set(int64Pointer(*pair.want))
		}
	}

	return modified, differs
}

func intPointerEquals(pointer *int, value int) bool {
	return pointer != nil && *pointer == value
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
