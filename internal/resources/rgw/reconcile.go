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
	existing, err := getUserWithRetry(ctx, client, spec.UID)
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

// getUserWithRetry calls GetUser, retrying only on transient connection errors (not on a
// definitive ErrNoSuchUser, which must surface immediately so the user is created).
func getUserWithRetry(ctx context.Context, client rgwAdminClient, uid string) (admin.User, error) {
	var lastErr error
	for attempt := 0; attempt < transientRetryAttempts; attempt++ {
		user, err := client.GetUser(ctx, admin.User{ID: uid})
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

func intPointer(value int) *int { return &value }

func intPointerEquals(pointer *int, value int) bool {
	return pointer != nil && *pointer == value
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
