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
type rgwAdminClient interface {
	GetUser(ctx context.Context, user admin.User) (admin.User, error)
	CreateUser(ctx context.Context, user admin.User) (admin.User, error)
	ModifyUser(ctx context.Context, user admin.User) (admin.User, error)
	AddUserCap(ctx context.Context, uid, caps string) ([]admin.UserCapSpec, error)
}

// adminCredentials holds the in-memory access/secret key pair for the cephdecl-admin system
// user. It never leaves this process and is never logged, serialized, or put in an error.
type adminCredentials struct {
	accessKey string
	secretKey string
}

// rgwKeyParse is the minimal shape of radosgw-admin / `rgw admin` user JSON needed to read
// the first key pair. Only keys are decoded; nothing here is logged.
type rgwKeyParse struct {
	Keys []struct {
		AccessKey string `json:"access_key"`
		SecretKey string `json:"secret_key"`
	} `json:"keys"`
}

// bootstrapAdminCredentials ensures the cephdecl-admin system user exists and returns its key
// pair. The primary path drives the mgr/rgw module over the live librados connection; if that
// module is unavailable (unsupported command), it falls back to `radosgw-admin` via the host
// command runner (cephadm shell). Credentials are parsed strictly in memory.
func bootstrapAdminCredentials(ctx context.Context, commander clusterCommander, runner clients.CommandRunner) (adminCredentials, error) {
	// Best-effort: enable the mgr/rgw module so `rgw admin` is dispatchable. Already-enabled
	// is success; genuine failures fall through to the radosgw-admin path below.
	_ = enableRGWModule(commander)

	infoArgs := []string{"user", "info", "--uid", adminUID}
	createArgs := []string{
		"user", "create",
		"--uid", adminUID,
		"--display-name", "cephdecl Admin",
		"--system",
		"--caps", "users=*;buckets=*;metadata=*;usage=*;zone=*;info=*",
	}

	// --- Primary path: mgr/rgw `rgw admin` ---
	output, err := runRGWAdminViaMgr(commander, infoArgs)
	switch {
	case err == nil:
		return parseAdminCredentials(output)
	case isUserNotFound(err):
		created, createErr := runRGWAdminViaMgr(commander, createArgs)
		if createErr != nil {
			return adminCredentials{}, fmt.Errorf("failed to create %s system user via mgr/rgw: %w", adminUID, scrubError(createErr))
		}
		return parseAdminCredentials(created)
	case !isUnsupportedCommand(err):
		return adminCredentials{}, fmt.Errorf("failed to query %s via mgr/rgw: %w", adminUID, scrubError(err))
	}

	// --- Fallback path: radosgw-admin over the host command runner ---
	output, err = runRadosgwAdmin(ctx, runner, infoArgs)
	switch {
	case err == nil:
		return parseAdminCredentials(output)
	case isUserNotFound(err):
		created, createErr := runRadosgwAdmin(ctx, runner, createArgs)
		if createErr != nil {
			return adminCredentials{}, fmt.Errorf("failed to create %s system user via radosgw-admin: %w", adminUID, scrubError(createErr))
		}
		return parseAdminCredentials(created)
	default:
		return adminCredentials{}, fmt.Errorf("failed to query %s via radosgw-admin: %w", adminUID, scrubError(err))
	}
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

// parseAdminCredentials extracts the first key pair from user JSON, in memory only.
func parseAdminCredentials(output []byte) (adminCredentials, error) {
	var parsed rgwKeyParse
	if err := json.Unmarshal(output, &parsed); err != nil {
		return adminCredentials{}, fmt.Errorf("failed to parse %s user info", adminUID)
	}
	if len(parsed.Keys) == 0 || parsed.Keys[0].AccessKey == "" || parsed.Keys[0].SecretKey == "" {
		return adminCredentials{}, fmt.Errorf("%s user info contained no usable key pair", adminUID)
	}
	return adminCredentials{
		accessKey: parsed.Keys[0].AccessKey,
		secretKey: parsed.Keys[0].SecretKey,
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
