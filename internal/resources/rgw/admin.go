package rgw

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/ceph/go-ceph/rgw/admin"

	"github.com/nizamial09/ceph-declarative/internal/clients"
)

// adminUID is the dedicated system user cephdecl provisions and then authenticates as for all
// Admin Ops API calls. It is created once (idempotently) per apply and its keys live only in
// memory.
const adminUID = "cephdecl-admin"

// clusterCommander is the narrow subset of cluster operations the RGW provider needs. The
// real *clients.RADOSClusterClient satisfies it via its generic MonCommandJSON/MgrCommandJSON
// passthroughs plus the existing orchestrator queries; tests supply a small fake. It
// deliberately does not embed clients.ClusterClient so fakes stay minimal.
type clusterCommander interface {
	MonCommandJSON(command map[string]any) ([]byte, error)
	MgrCommandJSON(command map[string]any) ([]byte, error)
	ListOrchestratorDaemons(daemonType string) ([]byte, error)
	ListOrchestratorHosts() ([]byte, error)
	ListOrchestratorServices(serviceType string) ([]byte, error)
}

// rgwAdminClient is the subset of the go-ceph Admin Ops API the provider uses, wrapped so
// reconciliation can be unit-tested without a live RGW. *admin.API satisfies it directly.
//
// v1 provisioning is create-if-absent only (see design/04-resource-provider-architecture.md), so
// this interface intentionally exposes no Modify*/AddUserCap methods: existing resources are left
// untouched. In-place updates are Planned / Future. Bucket creation itself is not an Admin Ops
// call (it is an S3 PutBucket, see rgwS3BucketCreator); the admin API is used only to check a
// bucket's existence (GetBucketInfo) and, for keyless owners, to re-link ownership (LinkBucket).
type rgwAdminClient interface {
	GetUser(ctx context.Context, user admin.User) (admin.User, error)
	CreateUser(ctx context.Context, user admin.User) (admin.User, error)
	GetAccount(ctx context.Context, accountID string) (admin.Account, error)
	CreateAccount(ctx context.Context, account admin.Account) (admin.Account, error)
	GetBucketInfo(ctx context.Context, bucket admin.Bucket) (admin.Bucket, error)
	LinkBucket(ctx context.Context, input admin.BucketLinkInput) error
	SetIndividualBucketQuota(ctx context.Context, quota admin.QuotaSpec) error
}

// adminCaps is the capability set granted to cephdecl-admin on creation. It includes
// accounts=* so account (IAM) users can be reconciled; existing admins created before account
// support are upgraded in place (see resolveAdminCredentials).
const adminCaps = "users=*;buckets=*;metadata=*;usage=*;zone=*;info=*;accounts=*"

// accountsCapType is the capability type that must be present for account Admin Ops.
const accountsCapType = "accounts"

// adminRunner runs one `rgw admin`-style invocation (user info/create, caps add) over a single
// transport — either the mgr/rgw module or the radosgw-admin fallback.
type adminRunner func(params []string) ([]byte, error)

// adminCredentials holds the in-memory access/secret key pair for the cephdecl-admin system
// user. It never leaves this process and is never logged, serialized, or put in an error.
type adminCredentials struct {
	accessKey string
	secretKey string
}

// capEntry is one capability ("type":"perm") in a user-info response.
type capEntry struct {
	Type string `json:"type"`
	Perm string `json:"perm"`
}

// rgwUserInfoParse is the minimal shape of radosgw-admin / `rgw admin` user JSON the provider
// reads: the first key pair and the capability list. Only these are decoded; nothing is logged.
type rgwUserInfoParse struct {
	Keys []struct {
		AccessKey string `json:"access_key"`
		SecretKey string `json:"secret_key"`
	} `json:"keys"`
	Caps []capEntry `json:"caps"`
}

// bootstrapAdminCredentials ensures the cephdecl-admin system user exists (with accounts=*) and
// returns its key pair. The primary path drives the mgr/rgw module over the live librados
// connection; if that module is unavailable (unsupported command), it falls back to
// `radosgw-admin` via the host command runner (cephadm shell). Credentials are parsed strictly
// in memory. An admin created by an earlier version without the accounts cap is upgraded in
// place so existing clusters gain account support seamlessly.
func bootstrapAdminCredentials(ctx context.Context, commander clusterCommander, runner clients.CommandRunner) (adminCredentials, error) {
	// Best-effort: enable the mgr/rgw module so `rgw admin` is dispatchable. Already-enabled
	// is success; genuine failures fall through to the radosgw-admin path below.
	_ = enableRGWModule(commander)

	mgrRunner := func(params []string) ([]byte, error) { return runRGWAdminViaMgr(commander, params) }
	creds, err := resolveAdminCredentials(mgrRunner)
	if err == nil {
		return creds, nil
	}
	if !isUnsupportedCommand(err) {
		return adminCredentials{}, err
	}

	// --- Fallback path: radosgw-admin over the host command runner ---
	hostRunner := func(params []string) ([]byte, error) { return runRadosgwAdmin(ctx, runner, params) }
	return resolveAdminCredentials(hostRunner)
}

// resolveAdminCredentials ensures cephdecl-admin exists over a single transport, upgrading its
// caps when accounts=* is missing, and returns its key pair. It is transport-agnostic so both
// the mgr/rgw and radosgw-admin paths share one control flow.
func resolveAdminCredentials(run adminRunner) (adminCredentials, error) {
	output, err := run([]string{"user", "info", "--uid", adminUID})
	switch {
	case err == nil:
		info, parseErr := parseUserInfo(output)
		if parseErr != nil {
			return adminCredentials{}, parseErr
		}
		if !hasAccountsCap(info.Caps) {
			if _, capErr := run([]string{"caps", "add", "--uid", adminUID, "--caps", "accounts=*"}); capErr != nil {
				return adminCredentials{}, fmt.Errorf("failed to grant accounts capability to %s: %w", adminUID, scrubError(capErr))
			}
		}
		return credentialsFromInfo(info)
	case isUserNotFound(err):
		created, createErr := run([]string{
			"user", "create",
			"--uid", adminUID,
			"--display-name", "cephdecl Admin",
			"--system",
			"--caps", adminCaps,
		})
		if createErr != nil {
			return adminCredentials{}, fmt.Errorf("failed to create %s system user: %w", adminUID, scrubError(createErr))
		}
		info, parseErr := parseUserInfo(created)
		if parseErr != nil {
			return adminCredentials{}, parseErr
		}
		return credentialsFromInfo(info)
	default:
		return adminCredentials{}, fmt.Errorf("failed to query %s: %w", adminUID, scrubError(err))
	}
}

// hasAccountsCap reports whether the parsed caps already include the accounts capability.
func hasAccountsCap(caps []capEntry) bool {
	for _, cap := range caps {
		if cap.Type == accountsCapType {
			return true
		}
	}
	return false
}

// enableRGWModule enables the mgr/rgw module, tolerating the already-enabled case.
func enableRGWModule(commander clusterCommander) error {
	_, err := commander.MonCommandJSON(map[string]any{
		"prefix": "mgr module enable",
		"module": "rgw",
	})
	if err == nil || isAlreadyEnabled(err) {
		return nil
	}
	return err
}

// runRGWAdminViaMgr invokes `ceph rgw admin -- <params>` through the mgr/rgw module.
func runRGWAdminViaMgr(commander clusterCommander, params []string) ([]byte, error) {
	return commander.MgrCommandJSON(map[string]any{
		"prefix": "rgw admin",
		"params": params,
	})
}

// runRadosgwAdmin invokes radosgw-admin on the host (direct binary or via cephadm shell),
// forcing JSON output so key parsing is stable.
func runRadosgwAdmin(ctx context.Context, runner clients.CommandRunner, args []string) ([]byte, error) {
	fullArgs := append(append([]string{}, args...), "--format", "json")
	return runner.RunCephTool(ctx, "radosgw-admin", fullArgs...)
}

// parseUserInfo decodes the cephdecl-admin user JSON (keys + caps) in memory only.
func parseUserInfo(output []byte) (rgwUserInfoParse, error) {
	var parsed rgwUserInfoParse
	if err := json.Unmarshal(output, &parsed); err != nil {
		return rgwUserInfoParse{}, fmt.Errorf("failed to parse %s user info", adminUID)
	}
	return parsed, nil
}

// credentialsFromInfo extracts the first key pair from parsed user info.
func credentialsFromInfo(info rgwUserInfoParse) (adminCredentials, error) {
	if len(info.Keys) == 0 || info.Keys[0].AccessKey == "" || info.Keys[0].SecretKey == "" {
		return adminCredentials{}, fmt.Errorf("%s user info contained no usable key pair", adminUID)
	}
	return adminCredentials{
		accessKey: info.Keys[0].AccessKey,
		secretKey: info.Keys[0].SecretKey,
	}, nil
}

// defaultAdminClientFactory builds a real Admin Ops API client bound to an endpoint.
func defaultAdminClientFactory(endpoint string, creds adminCredentials, httpClient admin.HTTPClient) (rgwAdminClient, error) {
	api, err := admin.New(endpoint, creds.accessKey, creds.secretKey, httpClient)
	if err != nil {
		return nil, fmt.Errorf("failed to build RGW admin client for %s: %w", endpoint, err)
	}
	return api, nil
}

// --- error classification -------------------------------------------------------------

// isUnsupportedCommand reports whether err indicates the mgr/rgw command is not available
// (module not loaded / command not recognized), so the caller should fall back.
func isUnsupportedCommand(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	for _, needle := range []string{
		"no valid command found",
		"unrecognized",
		"no handler found",
		"command not found",
		"module 'rgw'",
		"invalid command",
	} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// isUserNotFound reports whether err indicates the queried RGW user does not exist, so the
// caller should create it rather than treat it as fatal.
func isUserNotFound(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	for _, needle := range []string{
		"nosuchuser",
		"no user info",
		"could not fetch user info",
		"unable to fetch user info",
	} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// isAlreadyEnabled reports whether err is the benign "module already enabled" response.
func isAlreadyEnabled(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "already enabled")
}

// scrubError returns an error whose message has any access/secret key-looking content
// removed. radosgw-admin failures put stderr (not key JSON) in the message, but this is a
// defense-in-depth guard so a key can never ride out through an error path.
func scrubError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s", scrubSecrets(err.Error()))
}

// secretValuePattern matches an access/secret key token followed by its value in either JSON
// (`"access_key": "VALUE"`) or flag (`--access-key VALUE`, `secret_key=VALUE`) form. The value
// is captured so it can be replaced with a redaction marker.
var secretValuePattern = regexp.MustCompile(`(?i)((?:access|secret)[_-]key"?\s*[:=]?\s*"?)([^"'\s,}]+)`)

// scrubSecrets redacts obvious key material from free text, masking the value following any
// access_key/secret_key token (JSON or flag form).
func scrubSecrets(text string) string {
	return secretValuePattern.ReplaceAllString(text, "${1}[REDACTED]")
}
