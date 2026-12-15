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

func intPointer(value int) *int { return &value }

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
