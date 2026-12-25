package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/testutil"
)

func cancellationFixture(t *testing.T) (*OAuthClient, *OAuthTokenStore, <-chan struct{}, func()) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		enteredOnce.Do(func() { close(entered) })
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"late-token","token_type":"Bearer"}`))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(unblock)
	store, err := OpenOAuthTokenStore(credentialstore.Slot{Path: t.TempDir() + "/oauth.yaml", Namespace: credentialstore.NamespaceMCPOAuth, Context: oauthRecordContext})
	testutil.FailErr(t, "open OAuth credentials", err)
	client := NewOAuthClient(store, "")
	t.Cleanup(func() { client.Close(t.Context()) })
	client.pending["remote"] = pendingOAuth{
		ProviderID: "remote", State: "first", ClientID: "fixture", Verifier: "verifier",
		TokenURL: srv.URL, Resource: srv.URL + "/mcp", CreatedAt: time.Now(),
		route: hostRouteFor(t, srv.URL),
	}
	return client, store, entered, unblock
}

func TestOAuthCancellationClosesOnlyNamedListener(t *testing.T) {
	client, store, _, _ := cancellationFixture(t)
	testutil.FailErr(t, "save existing credentials", store.Put("remote", OAuthTokenRecord{AccessToken: "existing"}))
	listener, err := startCallbackListener(t.Context(), "first", func(callbackResult) error { return nil })
	testutil.FailErr(t, "start callback", err)
	pending := client.pending["remote"]
	pending.listener = listener
	client.pending["remote"] = pending
	client.pending["other"] = pendingOAuth{State: "other", CreatedAt: time.Now()}

	client.Cancel(t.Context(), "remote", "", "wrong")
	client.Cancel(t.Context(), "remote", "", "")
	select {
	case <-listener.done:
		t.Fatal("unrelated cancellation closed listener")
	default:
	}
	client.Cancel(t.Context(), "remote", "", "first")
	client.Cancel(t.Context(), "remote", "", "first")
	select {
	case <-listener.done:
	default:
		t.Fatal("cancellation did not stop listener")
	}
	if _, ok := client.pending["remote"]; ok {
		t.Fatal("canceled attempt remains pending")
	}
	if _, ok := client.pending["other"]; !ok {
		t.Fatal("cancellation removed another provider's attempt")
	}
	if token, ok := store.Get("remote"); !ok || token.AccessToken != "existing" {
		t.Fatal("cancellation changed existing credentials")
	}
	if err := client.Complete(t.Context(), "remote", "", OAuthCompleteRequest{State: "first", Code: "late"}); err == nil {
		t.Fatal("canceled attempt accepted a callback")
	}
}

func TestOAuthLateExchangeCannotPublishAfterRetirement(t *testing.T) {
	for _, action := range []string{"cancel", "replace", "revoke", "close"} {
		t.Run(action, func(t *testing.T) {
			client, store, entered, unblock := cancellationFixture(t)
			testutil.FailErr(t, "save existing credentials", store.Put("remote", OAuthTokenRecord{AccessToken: "existing"}))
			result := make(chan error, 1)
			go func() {
				result <- client.Complete(t.Context(), "remote", "", OAuthCompleteRequest{State: "first", Code: "code"})
			}()
			select {
			case <-entered:
			case <-t.Context().Done():
				t.Fatal("exchange did not reach token endpoint")
			}
			switch action {
			case "cancel":
				client.Cancel(t.Context(), "remote", "", "first")
			case "replace":
				client.mu.Lock()
				pending := client.pending["remote"]
				pending.State = "second"
				client.pending["remote"] = pending
				client.mu.Unlock()
				client.Cancel(t.Context(), "remote", "", "first")
			case "revoke":
				testutil.FailErr(t, "revoke credentials", client.Revoke(t.Context(), "remote"))
			case "close":
				client.Close(t.Context())
			}
			unblock()
			if err := <-result; err == nil {
				t.Fatal("retired authorization published late tokens")
			}
			token, ok := store.Get("remote")
			if action == "revoke" {
				if ok {
					t.Fatal("late exchange restored revoked credentials")
				}
			} else if !ok || token.AccessToken != "existing" {
				t.Fatal("late exchange replaced saved credentials")
			}
			if action == "replace" {
				if client.pending["remote"].State != "second" {
					t.Fatal("old exchange retired newer attempt")
				}
				testutil.FailErr(t, "complete newer attempt", client.Complete(t.Context(), "remote", "", OAuthCompleteRequest{State: "second", Code: "new-code"}))
				if saved, ok := store.Get("remote"); !ok || saved.AccessToken != "late-token" {
					t.Fatal("newer attempt did not save credentials")
				}
			}
		})
	}
}

func TestCloseJoinsASignInThatRedeemsItsCode(t *testing.T) {
	client, store, entered, _ := cancellationFixture(t)
	completed := make(chan error, 1)
	listener, redirect, err := client.bindCallback(t.Context(), "remote", "", "first", func(err error) { completed <- err })
	testutil.FailErr(t, "bind callback", err)
	t.Cleanup(func() { listener.finish(context.Background()) })
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, redirect+"?code=code&state=first", http.NoBody)
	testutil.FailErr(t, "build redirect", err)
	go func() {
		if response, err := http.DefaultClient.Do(request); err == nil {
			_ = response.Body.Close()
		}
	}()
	testutil.AwaitClosed(t, "the exchange reaches the token endpoint", entered)
	testutil.FailErr(t, "close", client.Close(t.Context()))
	select {
	case err := <-completed:
		if err == nil {
			t.Error("a closed client completed the sign-in")
		}
	default:
		t.Error("the sign-in still ran after the close")
	}
	if store.SignedIn("remote") {
		t.Error("a closed client stored tokens")
	}
}

func TestOAuthTokenPublicationIsSingleUse(t *testing.T) {
	client, store, _, _ := cancellationFixture(t)
	pending := client.pending["remote"]
	testutil.FailErr(t, "publish first exchange", client.commitAuthorization(t.Context(), "remote", pending, OAuthTokenRecord{AccessToken: "first-token"}))
	if err := client.commitAuthorization(t.Context(), "remote", pending, OAuthTokenRecord{AccessToken: "replayed-token"}); err == nil {
		t.Fatal("duplicate exchange published twice")
	}
	if token, ok := store.Get("remote"); !ok || token.AccessToken != "first-token" {
		t.Fatal("duplicate exchange replaced first token")
	}
}
