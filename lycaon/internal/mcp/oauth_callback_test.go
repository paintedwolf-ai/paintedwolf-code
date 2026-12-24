package mcp

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/testutil"
)

func waitForCallback(t *testing.T, got <-chan callbackResult) callbackResult {
	t.Helper()
	select {
	case res := <-got:
		return res
	case <-t.Context().Done():
		t.Fatal("callback listener never fired")
		return callbackResult{}
	}
}

// The browser lands on a live loopback listener and the host reads the code off the
// redirect.
func TestCallbackListenerReceivesCode(t *testing.T) {
	got := make(chan callbackResult, 1)
	l, err := startCallbackListener(t.Context(), "st-1", func(res callbackResult) error {
		got <- res
		return nil
	})
	testutil.FailErr(t, "startCallbackListener failed", err)
	t.Cleanup(func() { l.finish(t.Context()) })

	if !strings.HasPrefix(l.RedirectURI(), "http://127.0.0.1:") {
		t.Fatalf("redirect = %q want an IPv4 loopback URL", l.RedirectURI())
	}
	if !strings.HasSuffix(l.RedirectURI(), oauthCallbackPath) {
		t.Fatalf("redirect = %q missing callback path", l.RedirectURI())
	}

	resp, err := http.Get(l.RedirectURI() + "?code=abc123&state=st-1")
	testutil.FailErr(t, "http.Get failed", err)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("callback status = %d", resp.StatusCode)
	}

	res := waitForCallback(t, got)
	if res.Code != "abc123" || res.State != "st-1" {
		t.Fatalf("callback = %+v", res)
	}
}

// response_mode=form_post delivers the code in a POST body rather than the query.
func TestCallbackListenerAcceptsFormPost(t *testing.T) {
	got := make(chan callbackResult, 1)
	l, err := startCallbackListener(t.Context(), "st-2", func(res callbackResult) error {
		got <- res
		return nil
	})
	testutil.FailErr(t, "startCallbackListener failed", err)
	t.Cleanup(func() { l.finish(t.Context()) })

	form := url.Values{"code": {"posted"}, "state": {"st-2"}}
	resp, err := http.Post(l.RedirectURI(), "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	testutil.FailErr(t, "http.Post failed", err)
	defer func() { _ = resp.Body.Close() }()

	res := waitForCallback(t, got)
	if res.Code != "posted" || res.State != "st-2" {
		t.Fatalf("callback = %+v", res)
	}
}

// A user who declines at the consent screen is redirected with an error, not a code.
func TestCallbackListenerSurfacesAuthorizationError(t *testing.T) {
	got := make(chan callbackResult, 1)
	l, err := startCallbackListener(t.Context(), "st-3", func(res callbackResult) error {
		got <- res
		return nil
	})
	testutil.FailErr(t, "startCallbackListener failed", err)
	t.Cleanup(func() { l.finish(t.Context()) })

	resp, err := http.Get(l.RedirectURI() + "?error=access_denied&error_description=user+declined&state=st-3")
	testutil.FailErr(t, "http.Get failed", err)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("declined callback status = %d want 400", resp.StatusCode)
	}

	// The handler is never invoked for an authorization error: there is no code to
	// redeem, so nothing should reach the exchange.
	select {
	case res := <-got:
		t.Fatalf("handler ran for an authorization error: %+v", res)
	default:
	}
}

// The listener is one-shot. A second redirect carrying a replayed code must not find
// anything listening.
func TestCallbackListenerStopsAfterFirstRedirect(t *testing.T) {
	l, err := startCallbackListener(t.Context(), "st", func(callbackResult) error { return nil })
	testutil.FailErr(t, "startCallbackListener failed", err)
	t.Cleanup(func() { l.finish(t.Context()) })
	redirect := l.RedirectURI()

	resp, err := http.Get(redirect + "?code=one&state=st")
	testutil.FailErr(t, "http.Get failed", err)
	_ = resp.Body.Close()

	testutil.WaitFor(t, "the listener stops accepting redirects after the first one", func() bool {
		resp2, err := http.Get(redirect + "?code=two&state=st")
		if err != nil {
			return true
		}
		_ = resp2.Body.Close()
		return false
	})
}

// Anything on this computer can reach the listener. Only the answer to this
// sign-in ends the wait.
func TestCallbackListenerWaitsForTheAnswerToItsOwnSignIn(t *testing.T) {
	const state = "issued"
	answers := map[string]url.Values{
		"code":  {"code": {"abc"}},
		"error": {"error": {"access_denied"}},
		"both":  {"code": {"abc"}, "error": {"access_denied"}},
		"empty": {},
	}
	send := func(t *testing.T, method, redirect string, values url.Values) int {
		t.Helper()
		target, body := redirect+"?"+values.Encode(), ""
		if method == http.MethodPost {
			target, body = redirect, values.Encode()
		}
		req, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
		testutil.FailErr(t, "build callback", err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := http.DefaultClient.Do(req)
		testutil.FailErr(t, "the listener stopped before its answer came", err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	got := make(chan callbackResult, 1)
	l, err := startCallbackListener(t.Context(), state, func(res callbackResult) error {
		got <- res
		return nil
	})
	testutil.FailErr(t, "startCallbackListener failed", err)
	t.Cleanup(func() { l.finish(t.Context()) })

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		for name, answer := range answers {
			for _, foreign := range []string{"", "other", state} {
				if foreign == state && len(answer) > 0 {
					continue
				}
				values := url.Values{"state": {foreign}}
				for key, value := range answer {
					values[key] = value
				}
				if status := send(t, method, l.RedirectURI(), values); status != http.StatusBadRequest {
					t.Errorf("%s %s with state %q = %d, want 400", method, name, foreign, status)
				}
				select {
				case <-l.done:
					t.Fatalf("%s %s with state %q ended the wait", method, name, foreign)
				default:
				}
			}
		}
	}
	if status := send(t, http.MethodGet, l.RedirectURI(), url.Values{"code": {"real"}, "state": {state}}); status != http.StatusOK {
		t.Fatalf("the answer to this sign-in = %d, want 200", status)
	}
	if res := waitForCallback(t, got); res.Code != "real" {
		t.Fatalf("redeemed %+v, want the answer to this sign-in", res)
	}
}

// Expired authorizations cannot redeem their PKCE verifier.
func TestPendingOAuthExpires(t *testing.T) {
	store, err := OpenOAuthTokenStore(credentialstore.Slot{Path: t.TempDir() + "/oauth.yaml", Namespace: credentialstore.NamespaceMCPOAuth, Context: oauthRecordContext})
	testutil.FailErr(t, "open OAuth credentials", err)
	client := NewOAuthClient(store, "http://127.0.0.1:1/callback", nil)

	now := time.Now()
	client.now = func() time.Time { return now }
	client.mu.Lock()
	client.pending["srv"] = pendingOAuth{ProviderID: "srv", State: "st", CreatedAt: now}
	client.mu.Unlock()

	now = now.Add(pendingOAuthTTL + time.Minute)
	err = client.Complete(t.Context(), "srv", "", OAuthCompleteRequest{Code: "c", State: "st"})
	if err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("Complete on an expired authorization = %v want expiry", err)
	}
	client.mu.Lock()
	_, still := client.pending["srv"]
	client.mu.Unlock()
	if still {
		t.Fatal("expired authorization stayed pending")
	}
}
