package mcp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every way a sign-in can end is reported to the app, once, for its own attempt.
func TestEveryEndOfASignInIsReported(t *testing.T) {
	type signIn struct {
		client   *OAuthClient
		redirect string
		tokens   int
		now      time.Time
	}
	answer := func(t *testing.T, s *signIn, values url.Values) {
		t.Helper()
		values.Set("state", "issued")
		resp, err := http.Get(s.redirect + "?" + values.Encode())
		testutil.FailErr(t, "answer the sign-in", err)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	ends := map[api.McpSignInOutcome]struct {
		code string
		end  func(t *testing.T, s *signIn)
	}{
		api.McpSignInOutcomeWaiting: {"", func(*testing.T, *signIn) {}},
		api.McpSignInOutcomeSignedIn: {"", func(t *testing.T, s *signIn) {
			answer(t, s, url.Values{"code": {"code"}})
		}},
		api.McpSignInOutcomeDeclined: {CodeSignInDeclined, func(t *testing.T, s *signIn) {
			answer(t, s, url.Values{"error": {"access_denied"}})
		}},
		api.McpSignInOutcomeFailed: {CodeOAuthFailed, func(t *testing.T, s *signIn) {
			answer(t, s, url.Values{"error": {"server_error"}})
		}},
		api.McpSignInOutcomeNotRedeemed: {CodeOAuthFailed, func(t *testing.T, s *signIn) {
			s.tokens = http.StatusBadRequest
			answer(t, s, url.Values{"code": {"code"}})
		}},
		api.McpSignInOutcomeExpired: {CodeSignInExpired, func(_ *testing.T, s *signIn) {
			s.now = s.now.Add(pendingOAuthTTL + time.Second)
		}},
		api.McpSignInOutcomeCanceled: {"", func(t *testing.T, s *signIn) {
			s.client.Cancel(t.Context(), "remote", "", "issued")
		}},
	}
	for _, outcome := range api.AllMcpSignInOutcomeValues() {
		t.Run(string(outcome), func(t *testing.T) {
			s := &signIn{tokens: http.StatusOK, now: time.Now()}
			tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(s.tokens)
				_, _ = io.WriteString(w, `{"access_token":"access","token_type":"Bearer","expires_in":3600}`)
			}))
			t.Cleanup(tokens.Close)
			store, err := OpenOAuthTokenStore(credentialstore.Slot{Path: t.TempDir() + "/oauth.yaml", Namespace: credentialstore.NamespaceMCPOAuth, Context: oauthRecordContext})
			testutil.FailErr(t, "open OAuth credentials", err)
			s.client = NewOAuthClient(store, "")
			s.client.now = func() time.Time { return s.now }
			listener, redirect, err := s.client.bindCallback(t.Context(), "remote", "", "issued", nil)
			testutil.FailErr(t, "wait for the answer", err)
			t.Cleanup(func() { listener.finish(t.Context()) })
			s.redirect = redirect
			s.client.pending["remote"] = pendingOAuth{
				Attempt: "attempt", ProviderID: "remote", State: "issued", TokenURL: tokens.URL, CreatedAt: s.now, listener: listener, route: hostRouteFor(t, tokens.URL),
			}

			want, ok := ends[outcome]
			if !ok {
				t.Fatalf("no sign-in here ends as %q", outcome)
			}
			want.end(t, s)
			for range 2 {
				got := s.client.SignIn(t.Context(), "remote")
				if got == nil || got.AttemptID != "attempt" || got.Outcome != outcome || got.Code != want.code {
					t.Fatalf("sign-in = %+v, want %s with code %q", got, outcome, want.code)
				}
			}
			ended := false
			select {
			case <-listener.done:
				ended = true
			default:
			}
			if waiting := outcome == api.McpSignInOutcomeWaiting; ended == waiting {
				t.Errorf("listener stopped = %t for %s", ended, outcome)
			}
			if saved := store.SignedIn("remote"); saved != (outcome == api.McpSignInOutcomeSignedIn) {
				t.Errorf("tokens saved = %t for %s", saved, outcome)
			}

			s.client.mu.Lock()
			s.client.pending["remote"] = pendingOAuth{Attempt: "next", State: "next", CreatedAt: s.now}
			s.client.mu.Unlock()
			s.client.end(t.Context(), "remote", "issued", api.McpSignInOutcomeFailed, nil)
			if got := s.client.SignIn(t.Context(), "remote"); got.AttemptID != "next" || got.Outcome != api.McpSignInOutcomeWaiting {
				t.Errorf("a late end of the old attempt changed the new one: %+v", got)
			}
		})
	}
}
