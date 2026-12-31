package mcp

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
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
// sign-in ends the wait and redeems a code.
func TestSignInWaitsForItsOwnAnswer(t *testing.T) {
	const state = "issued"
	redeemed := make(chan string, 1)
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redeemed <- r.FormValue("code")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"access","token_type":"Bearer","expires_in":3600}`)
	}))
	t.Cleanup(tokens.Close)
	store, err := OpenOAuthTokenStore(credentialstore.Slot{Path: t.TempDir() + "/oauth.yaml", Namespace: credentialstore.NamespaceMCPOAuth, Context: oauthRecordContext})
	testutil.FailErr(t, "open OAuth credentials", err)
	client := NewOAuthClient(store, "", nil)
	l, redirect, err := client.bindCallback(t.Context(), "remote", "", state, nil)
	testutil.FailErr(t, "wait for the answer", err)
	t.Cleanup(func() { l.finish(t.Context()) })
	client.mu.Lock()
	client.pending["remote"] = pendingOAuth{ProviderID: "remote", State: state, TokenURL: tokens.URL, CreatedAt: time.Now(), listener: l}
	client.mu.Unlock()

	answers := map[string]url.Values{
		"code":  {"code": {"abc"}},
		"error": {"error": {"access_denied"}},
		"both":  {"code": {"abc"}, "error": {"access_denied"}},
		"empty": {},
	}
	send := func(t *testing.T, method string, values url.Values) (int, string) {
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
		defer func() { _ = resp.Body.Close() }()
		page, err := io.ReadAll(resp.Body)
		testutil.FailErr(t, "read the page", err)
		return resp.StatusCode, string(page)
	}
	failed := httptest.NewRecorder()
	writeCallbackPage(failed, errors.New("declined"))
	refuse := func(t *testing.T, name, method string, values url.Values) {
		t.Helper()
		if status, page := send(t, method, values); status != http.StatusBadRequest || page != failed.Body.String() {
			t.Errorf("%s %s = %d %q, want the page of a failed sign-in", method, name, status, page)
		}
		select {
		case <-l.done:
			t.Fatalf("%s %s ended the wait", method, name)
		case code := <-redeemed:
			t.Fatalf("%s %s redeemed %q", method, name, code)
		default:
		}
	}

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
				refuse(t, name+" with state "+strconv.Quote(foreign), method, values)
			}
		}
	}
	refuse(t, "an answer larger than any real one", http.MethodPost,
		url.Values{"code": {"abc"}, "state": {state}, "a": {strings.Repeat("x", maxCallbackBody)}})

	if status, _ := send(t, http.MethodGet, url.Values{"code": {"real"}, "state": {state}}); status != http.StatusOK {
		t.Fatalf("the answer to this sign-in = %d, want 200", status)
	}
	if code := <-redeemed; code != "real" || store.AccessToken("remote") != "access" {
		t.Fatalf("redeemed %q, want the answer to this sign-in", code)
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
