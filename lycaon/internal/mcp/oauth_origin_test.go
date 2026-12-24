package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Codes, refresh tokens and client secrets travel in the body, which net/http
// sends again on a 307 or 308.
func TestTokenRequestsStayAtTheTokenEndpointsOrigin(t *testing.T) {
	grants := map[string]func(ctx context.Context, client *OAuthClient) error{
		"authorization_code": func(ctx context.Context, client *OAuthClient) error {
			return client.Complete(ctx, "remote", "", OAuthCompleteRequest{Code: "code", State: "state"})
		},
		"refresh_token": func(ctx context.Context, client *OAuthClient) error {
			_, err := client.RefreshAccessToken(ctx, "remote")
			return err
		},
	}
	for name, exchange := range grants {
		for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			t.Run(name+"/"+strconv.Itoa(status), func(t *testing.T) {
				var reached atomic.Int32
				elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					reached.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"other","token_type":"Bearer"}`))
				}))
				t.Cleanup(elsewhere.Close)
				endpoint := httptest.NewServer(http.RedirectHandler(elsewhere.URL, status))
				t.Cleanup(endpoint.Close)

				store, err := OpenOAuthTokenStore(credentialstore.Slot{Path: t.TempDir() + "/oauth.yaml", Namespace: credentialstore.NamespaceMCPOAuth, Context: oauthRecordContext})
				testutil.FailErr(t, "open OAuth credentials", err)
				saved := OAuthTokenRecord{
					AccessToken: "old", RefreshToken: "refresh", ClientID: "client", ClientSecret: "secret",
					TokenURL: endpoint.URL, Expiry: time.Now().Add(-time.Hour),
				}
				testutil.FailErr(t, "save expired credentials", store.Put("remote", saved))
				client := NewOAuthClient(store, "", nil)
				client.pending["remote"] = pendingOAuth{
					ProviderID: "remote", State: "state", ClientID: "client", ClientSecret: "secret",
					Verifier: "verifier", TokenURL: endpoint.URL, CreatedAt: time.Now(),
				}

				if err := exchange(t.Context(), client); err == nil {
					t.Error("a redirected token request succeeded")
				}
				if n := reached.Load(); n != 0 {
					t.Errorf("the credentials reached another origin %d times", n)
				}
				if kept, ok := store.Get("remote"); !ok || kept.RefreshToken != saved.RefreshToken {
					t.Error("the saved sign-in was lost")
				}
			})
		}
	}
}
