package rgw

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

const (
	testAccessKey = "AKIAEXAMPLEACCESSKEY"
	testSecretKey = "s3cr3tVALUEshouldNEVERleak"
)

// userInfoJSON returns admin user info that already carries the accounts cap, so the common
// bootstrap path performs no cap upgrade.
func userInfoJSON(access, secret string) []byte {
	return []byte(fmt.Sprintf(`{"user_id":"cephdecl-admin","keys":[{"user":"cephdecl-admin","access_key":%q,"secret_key":%q}],"caps":[{"type":"users","perm":"*"},{"type":"accounts","perm":"*"}]}`, access, secret))
}

// userInfoJSONNoAccountsCap returns admin user info lacking the accounts cap, to exercise the
// in-place upgrade path.
func userInfoJSONNoAccountsCap(access, secret string) []byte {
	return []byte(fmt.Sprintf(`{"user_id":"cephdecl-admin","keys":[{"user":"cephdecl-admin","access_key":%q,"secret_key":%q}],"caps":[{"type":"users","perm":"*"}]}`, access, secret))
}

// paramsOf extracts the string params of an `rgw admin` mgr command.
func paramsOf(command map[string]any) []string {
	raw, _ := command["params"].([]string)
	return raw
}

func TestBootstrapAdminCredentialsExistingUser(t *testing.T) {
	commander := &fakeCommander{
		mgrFunc: func(command map[string]any) ([]byte, error) {
			params := paramsOf(command)
			if len(params) >= 2 && params[0] == "user" && params[1] == "info" {
				return userInfoJSON(testAccessKey, testSecretKey), nil
			}
			return nil, fmt.Errorf("unexpected create call for existing user: %v", params)
		},
	}

	creds, err := bootstrapAdminCredentials(context.Background(), commander, &fakeRunner{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if creds.accessKey != testAccessKey || creds.secretKey != testSecretKey {
		t.Fatalf("credentials not parsed correctly")
	}
}

func TestBootstrapAdminCredentialsUpgradesAccountsCap(t *testing.T) {
	var capsAdded bool
	commander := &fakeCommander{
		mgrFunc: func(command map[string]any) ([]byte, error) {
			params := paramsOf(command)
			switch {
			case len(params) >= 2 && params[0] == "user" && params[1] == "info":
				return userInfoJSONNoAccountsCap(testAccessKey, testSecretKey), nil
			case len(params) >= 2 && params[0] == "caps" && params[1] == "add":
				capsAdded = true
				joined := strings.Join(params, " ")
				if !strings.Contains(joined, "--uid cephdecl-admin") || !strings.Contains(joined, "accounts=*") {
					t.Fatalf("unexpected caps add params: %v", params)
				}
				return userInfoJSON(testAccessKey, testSecretKey), nil
			}
			return nil, fmt.Errorf("unexpected params: %v", params)
		},
	}

	creds, err := bootstrapAdminCredentials(context.Background(), commander, &fakeRunner{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !capsAdded {
		t.Fatal("expected accounts=* cap to be added to an existing admin missing it")
	}
	if creds.accessKey != testAccessKey {
		t.Fatalf("credentials not returned after cap upgrade")
	}
}

func TestBootstrapAdminCredentialsCreatesWithAccountsCap(t *testing.T) {
	commander := &fakeCommander{
		mgrFunc: func(command map[string]any) ([]byte, error) {
			params := paramsOf(command)
			switch {
			case len(params) >= 2 && params[1] == "info":
				return nil, fmt.Errorf("NoSuchUser")
			case len(params) >= 2 && params[1] == "create":
				if !strings.Contains(strings.Join(params, " "), "accounts=*") {
					t.Fatalf("admin create must include accounts=*: %v", params)
				}
				return userInfoJSON(testAccessKey, testSecretKey), nil
			}
			return nil, fmt.Errorf("unexpected params: %v", params)
		},
	}
	if _, err := bootstrapAdminCredentials(context.Background(), commander, &fakeRunner{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBootstrapAdminCredentialsCreatesWhenMissing(t *testing.T) {
	createCalled := false
	commander := &fakeCommander{
		mgrFunc: func(command map[string]any) ([]byte, error) {
			params := paramsOf(command)
			switch {
			case len(params) >= 2 && params[1] == "info":
				return nil, fmt.Errorf("NoSuchUser")
			case len(params) >= 2 && params[1] == "create":
				createCalled = true
				assertSystemAdminCreate(t, params)
				return userInfoJSON(testAccessKey, testSecretKey), nil
			}
			return nil, fmt.Errorf("unexpected params: %v", params)
		},
	}

	creds, err := bootstrapAdminCredentials(context.Background(), commander, &fakeRunner{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !createCalled {
		t.Fatal("expected create to be called for a missing admin user")
	}
	if creds.accessKey != testAccessKey {
		t.Fatalf("unexpected access key")
	}
}

func TestBootstrapAdminCredentialsFallsBackToRadosgwAdmin(t *testing.T) {
	var cephToolArgs [][]string
	commander := &fakeCommander{
		mgrFunc: func(map[string]any) ([]byte, error) {
			// mgr/rgw module not available at all.
			return nil, fmt.Errorf("Error ENOSYS: no valid command found")
		},
	}
	runner := &fakeRunner{
		runCephTool: func(_ context.Context, tool string, args ...string) ([]byte, error) {
			if tool != "radosgw-admin" {
				t.Fatalf("expected radosgw-admin, got %q", tool)
			}
			cephToolArgs = append(cephToolArgs, args)
			if len(args) >= 2 && args[1] == "info" {
				return nil, fmt.Errorf("could not fetch user info: no user info saved")
			}
			return userInfoJSON(testAccessKey, testSecretKey), nil
		},
	}

	creds, err := bootstrapAdminCredentials(context.Background(), commander, runner)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if creds.secretKey != testSecretKey {
		t.Fatalf("fallback did not parse credentials")
	}
	if len(cephToolArgs) != 2 {
		t.Fatalf("expected info then create via radosgw-admin, got %d calls", len(cephToolArgs))
	}
	// The fallback must force JSON output for stable parsing.
	if !containsPair(cephToolArgs[0], "--format", "json") {
		t.Fatalf("radosgw-admin call missing --format json: %v", cephToolArgs[0])
	}
}

func TestBootstrapAdminCredentialsNeverLeaksSecretInError(t *testing.T) {
	commander := &fakeCommander{
		mgrFunc: func(command map[string]any) ([]byte, error) {
			params := paramsOf(command)
			if len(params) >= 2 && params[1] == "info" {
				return nil, fmt.Errorf("NoSuchUser")
			}
			// Create fails with an error that (pathologically) echoes key material.
			return nil, fmt.Errorf("creation failed: secret_key=%s access_key=%s", testSecretKey, testAccessKey)
		},
	}

	_, err := bootstrapAdminCredentials(context.Background(), commander, &fakeRunner{})
	if err == nil {
		t.Fatal("expected create failure error")
	}
	if strings.Contains(err.Error(), testSecretKey) || strings.Contains(err.Error(), testAccessKey) {
		t.Fatalf("error leaked key material: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected redaction marker in scrubbed error: %q", err.Error())
	}
}

func TestEnableRGWModuleToleratesAlreadyEnabled(t *testing.T) {
	commander := &fakeCommander{
		monFunc: func(map[string]any) ([]byte, error) {
			return nil, fmt.Errorf("Error ENOENT: module 'rgw' is already enabled")
		},
	}
	if err := enableRGWModule(commander); err != nil {
		t.Fatalf("already-enabled must be treated as success, got %v", err)
	}
}

func TestScrubSecrets(t *testing.T) {
	cases := []string{
		`{"access_key":"AK123","secret_key":"SK456"}`,
		`--access-key AK123 --secret-key SK456`,
		`secret_key=SK456 access_key=AK123`,
	}
	for _, text := range cases {
		scrubbed := scrubSecrets(text)
		if strings.Contains(scrubbed, "AK123") || strings.Contains(scrubbed, "SK456") {
			t.Fatalf("scrubSecrets left key material: %q -> %q", text, scrubbed)
		}
	}
}

func assertSystemAdminCreate(t *testing.T, params []string) {
	t.Helper()
	joined := strings.Join(params, " ")
	for _, want := range []string{"--uid cephdecl-admin", "--system", "--caps"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("admin create missing %q: %v", want, params)
		}
	}
}

func containsPair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}
