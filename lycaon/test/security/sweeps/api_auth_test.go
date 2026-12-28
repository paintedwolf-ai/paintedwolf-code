package sweeps

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/test/security"

	"github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/presence"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// TestBearerTokenAdmission checks what each credential earns on one server:
// none and a wrong one are refused with the declared error, the right one is
// served, health needs none, and a session request naming a directory is
// refused at decode. Every operation's refusal is swept by TestAPIConformance.
func TestBearerTokenAdmission(t *testing.T) {
	srv := wiring.BuildForTest(t).Server
	sessID := "00000000-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		name, method, path, authorization, body string
		status                                  int
		code                                    wire.ApiErrorCode
		openAPIPath                             string
		params                                  map[string]string
	}{
		{name: "no token", method: http.MethodGet, path: "/v1/projects", status: http.StatusUnauthorized, code: wire.ApiErrorCodeUnauthorized},
		{name: "no token on a session matches the declared error", method: http.MethodGet, path: "/v1/sessions/" + sessID,
			status: http.StatusUnauthorized, code: wire.ApiErrorCodeUnauthorized, openAPIPath: "/v1/sessions/{id}", params: map[string]string{"id": sessID}},
		{name: "wrong token", method: http.MethodGet, path: "/v1/projects", authorization: "Bearer wrong-token", status: http.StatusUnauthorized, code: wire.ApiErrorCodeUnauthorized},
		{name: "valid token", method: http.MethodGet, path: "/v1/projects", authorization: "Bearer " + os.Getenv("LYCAON_API_TOKEN"), status: http.StatusOK},
		{name: "health needs no token", method: http.MethodGet, path: "/health", status: http.StatusOK},
		{name: "a session names no project directory", method: http.MethodPost, path: "/v1/sessions", authorization: "Bearer " + os.Getenv("LYCAON_API_TOKEN"),
			body: `{"project_dir":"/tmp","posture":"build"}`, status: http.StatusBadRequest, code: wire.ApiErrorCodeInvalidJson},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, body)
			if tc.authorization != "" {
				req.Header.Set("Authorization", tc.authorization)
			}
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
			}
			if tc.code != "" {
				if got := security.DecodeAPIError(t, w).Code; got != tc.code {
					t.Fatalf("code = %q, want %q", got, tc.code)
				}
			}
			if tc.openAPIPath != "" {
				security.AssertResponseMatchesOpenAPI(t, w, tc.method, tc.openAPIPath, tc.params)
			}
		})
	}
}

// The desktop reports stepping away, including input idle, through one lock
// route; unlock lifetime reasons that do not describe leaving are refused.
func TestVaultLockAcceptsStepAwayReasonsOnly(t *testing.T) {
	srv := wiring.BuildForTest(t).Server
	project := security.CreateTestProjectHTTP(t, srv, t.TempDir())
	chatA := security.CreateSessionForProjectHTTP(t, srv, project.ID, wire.SessionPostureBuild)
	chatB := security.CreateSessionForProjectHTTP(t, srv, project.ID, wire.SessionPostureBuild)
	unlocks := srv.Admin.Capabilities.HeldValues.Vault

	readVault := func(chatID string) wire.ChatVault {
		t.Helper()
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, security.AuthedRequest(t, http.MethodGet, "/v1/sessions/"+chatID+"/vault", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("get chat vault %s: status %d body %s", chatID, w.Code, w.Body.String())
		}
		var state wire.ChatVault
		testutil.FailErr(t, "decode chat vault", json.Unmarshal(w.Body.Bytes(), &state))
		return state
	}

	seedUnlocked := func(tag string) {
		t.Helper()
		now := time.Now().UTC()
		for i, chatID := range []string{chatA.ID, chatB.ID} {
			unlocks.Open(presence.NewUnlock(chatID, presence.Verified{
				ChallengeID:   tag + "-" + string(rune('a'+i)),
				PersonID:      "test-person",
				Authenticator: string(wire.PresenceAuthenticatorMacOS),
				WindowLabel:   "main",
				VerifiedAt:    now,
			}))
			if !readVault(chatID).Unlocked {
				t.Fatalf("%s: seeded chat %s did not report unlocked", tag, chatID)
			}
		}
	}

	seedUnlocked("invalid")
	for _, reason := range []string{"manual", "idle", "ceiling", "restart", "elsewhere"} {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, security.AuthedRequest(t, http.MethodPost, "/v1/vault/lock", strings.NewReader(`{"reason":"`+reason+`"}`)))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d body %s", reason, w.Code, w.Body.String())
		}
		if !readVault(chatA.ID).Unlocked || !readVault(chatB.ID).Unlocked {
			t.Fatalf("%s: invalid lock reason altered active chat vault state", reason)
		}
	}

	for _, reason := range []string{"screen_locked", "sleep", "away", "app_quit"} {
		seedUnlocked(reason)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, security.AuthedRequest(t, http.MethodPost, "/v1/vault/lock", strings.NewReader(`{"reason":"`+reason+`"}`)))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d body %s", reason, w.Code, w.Body.String())
		}
		security.AssertResponseMatchesOpenAPI(t, w, http.MethodPost, "/v1/vault/lock", nil)
		var resp wire.LockVaultResponse
		testutil.FailErr(t, "decode lock vault response", json.Unmarshal(w.Body.Bytes(), &resp))
		if resp.Locked != 2 {
			t.Fatalf("%s: locked = %d, want 2", reason, resp.Locked)
		}
		if readVault(chatA.ID).Unlocked || readVault(chatB.ID).Unlocked {
			t.Fatalf("%s: active chats remained unlocked after vault lock", reason)
		}

		// A repeated lock with no active unlocks reports zero locked chats.
		repeat := httptest.NewRecorder()
		srv.ServeHTTP(repeat, security.AuthedRequest(t, http.MethodPost, "/v1/vault/lock", strings.NewReader(`{"reason":"`+reason+`"}`)))
		if repeat.Code != http.StatusOK {
			t.Fatalf("%s repeat: status %d body %s", reason, repeat.Code, repeat.Body.String())
		}
		var repeatResp wire.LockVaultResponse
		testutil.FailErr(t, "decode repeated lock vault response", json.Unmarshal(repeat.Body.Bytes(), &repeatResp))
		if repeatResp.Locked != 0 {
			t.Fatalf("%s repeat: locked = %d, want 0", reason, repeatResp.Locked)
		}
	}
}

func TestResolveAPITokenFromEnv(t *testing.T) {
	t.Setenv("LYCAON_API_TOKEN", "env-token-123")
	got, err := api.ResolveAPIToken()
	testutil.FailErr(t, "api.ResolveAPIToken failed", err)
	if got != "env-token-123" {
		t.Fatalf("token = %q", got)
	}
}

func TestCreateProjectAllowsUserSelectedPath(t *testing.T) {
	dir := t.TempDir()

	srv := wiring.BuildForTest(t).Server
	req := security.AuthedRequest(t, http.MethodPost, "/v1/projects", strings.NewReader(`{"roots":[{"path":"`+dir+`"}]}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
}

func TestCreateProjectAllowsAnyExistingDirectoryWhileActionGuardStaysFailClosed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, path := range []string{
		filepath.Join(home, ".config"),
		filepath.Join(home, ".ssh"),
		filepath.Join(home, "Library", "Keychains"),
	} {
		testutil.FailErr(t, "create fixture directory", os.MkdirAll(path, 0o700))
	}
	srv := wiring.BuildForTest(t).Server
	cfgRoot, err := configdir.Root()
	testutil.FailErr(t, "resolve configdir root", err)
	testutil.FailErr(t, "create configdir root", os.MkdirAll(cfgRoot, 0o700))

	attach := func(t *testing.T, path string) (int, string) {
		t.Helper()
		req := security.AuthedRequest(t, http.MethodPost, "/v1/projects", strings.NewReader(`{"roots":[{"path":"`+path+`"}]}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code >= 200 && w.Code < 300 {
			return w.Code, ""
		}
		return w.Code, string(security.DecodeAPIError(t, w).Code)
	}

	type refusal struct{ code, reason string }
	secretStore := &refusal{policycode.SandboxCapabilityRequestInvalid.String(), confine.WriteRootCodeSecretStore}
	cases := []struct {
		name string
		path string
		want *refusal
	}{
		{"home directory", home, nil},
		{"dot-config directory", filepath.Join(home, ".config"), nil},
		{"ssh directory", filepath.Join(home, ".ssh"), secretStore},
		{"credential store", filepath.Join(home, "Library", "Keychains"), secretStore},
		{"device config root", cfgRoot, secretStore},
		{"ordinary folder", t.TempDir(), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, code := attach(t, tc.path)
			if status != http.StatusCreated {
				t.Fatalf("%s (%s): status = %d code = %q, want 201 Created", tc.name, tc.path, status, code)
			}
			reject := tools.ValidateAttachedRootsForAction([]string{tc.path})
			switch {
			case tc.want == nil && reject != nil:
				t.Fatalf("%s: action refused with %s %v, want allowed", tc.name, reject.Code, reject.Data)
			case tc.want != nil && reject == nil:
				t.Fatalf("%s: action allowed, want %s %s", tc.name, tc.want.code, tc.want.reason)
			case tc.want != nil && (reject.Code.String() != tc.want.code || reject.Data["reason"] != tc.want.reason):
				t.Fatalf("%s: refusal = %s %v, want %s %s", tc.name, reject.Code, reject.Data["reason"], tc.want.code, tc.want.reason)
			}
		})
	}
}
