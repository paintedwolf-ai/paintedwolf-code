package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/testutil"
)

// signInWorld is a provider whose sign-in names one address on another host.
type signInWorld struct {
	provider string
	names    string
	named    string
	addrs    map[string]netip.Addr
	reached  map[string]bool
}

func (w *signInWorld) base(field string) string {
	if field == w.names {
		return "https://" + w.named
	}
	return "https://" + w.provider
}

func (w *signInWorld) network() oauthNetwork {
	return oauthNetwork{
		resolve: func(_ context.Context, host string, allow func(netip.Addr) bool) ([]netip.Addr, error) {
			addr, ok := w.addrs[host]
			if !ok || !allow(addr) {
				return nil, &egress.DestinationDeniedError{Reason: "blocked: " + host}
			}
			return []netip.Addr{addr}, nil
		},
		transport: func(target *url.URL, _ []netip.Addr) http.RoundTripper {
			return handlerTransport(func(rw http.ResponseWriter, r *http.Request) {
				w.reached[target.Hostname()] = true
				w.serve(rw, r)
			})
		},
	}
}

type handlerTransport http.HandlerFunc

func (h handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	h(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func (w *signInWorld) serve(rw http.ResponseWriter, r *http.Request) {
	answer := func(v any) {
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(v)
	}
	switch r.URL.Path {
	case "/mcp":
		rw.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+w.base("resource_metadata")+`/prm"`)
		rw.WriteHeader(http.StatusUnauthorized)
	case "/prm":
		if w.names == "metadata_redirect" && r.URL.Hostname() == w.provider {
			http.Redirect(rw, r, w.base("metadata_redirect")+"/prm", http.StatusFound)
			return
		}
		answer(map[string]any{"resource": "https://" + w.provider + "/mcp", "authorization_servers": []string{w.base("authorization_server")}})
	case "/.well-known/oauth-authorization-server":
		answer(map[string]any{
			"issuer":                           w.base("authorization_server"),
			"authorization_endpoint":           w.base("authorization_endpoint") + "/authorize",
			"token_endpoint":                   w.base("token_endpoint") + "/token",
			"registration_endpoint":            w.base("registration_endpoint") + "/register",
			"response_types_supported":         []string{"code"},
			"code_challenge_methods_supported": []string{"S256"},
		})
	case "/register":
		answer(map[string]any{"client_id": "client", "redirect_uris": []string{"http://127.0.0.1:1/callback"}})
	case "/token":
		answer(map[string]any{"access_token": "access", "token_type": "Bearer", "expires_in": 3600})
	default:
		rw.WriteHeader(http.StatusNotFound)
	}
}

// signIn runs the whole flow and returns the page the person would be sent to.
func (w *signInWorld) signIn(ctx context.Context, client *OAuthClient, entry MCPProviderEntry) (string, error) {
	start, err := client.Start(ctx, entry, "", nil)
	if err != nil {
		return "", err
	}
	return start.AuthorizeURL, client.Complete(ctx, entry.ID, "", OAuthCompleteRequest{Code: "code", State: start.State})
}

// A server may send a sign-in as far away as it is itself, or farther, and never nearer.
func TestSignInReachesOnlyAddressesTheProviderMayName(t *testing.T) {
	addrs := map[string]string{
		"public":      "93.184.215.14",
		"private":     "10.9.9.9",
		"loopback":    "127.0.0.2",
		"link_local":  "169.254.169.254",
		"unspecified": "0.0.0.0",
		"mapped":      "::ffff:127.0.0.1",
	}
	mayName := map[string][]string{
		"public":   {"public"},
		"private":  {"public", "private"},
		"loopback": {"public", "private", "loopback", "mapped"},
	}
	fields := []string{
		"resource_metadata", "metadata_redirect", "authorization_server",
		"authorization_endpoint", "token_endpoint", "registration_endpoint", "saved_token_endpoint",
	}
	for position, reachable := range mayName {
		for kind, addr := range addrs {
			for _, field := range fields {
				t.Run(position+"/"+kind+"/"+field, func(t *testing.T) {
					w := &signInWorld{
						provider: "provider.example", names: field, named: "named.example", reached: map[string]bool{},
						addrs: map[string]netip.Addr{
							"provider.example": netip.MustParseAddr(addrs[position]),
							"named.example":    netip.MustParseAddr(addr),
						},
					}
					store, err := OpenOAuthTokenStore(credentialstore.Slot{Path: t.TempDir() + "/oauth.yaml", Namespace: credentialstore.NamespaceMCPOAuth, Context: oauthRecordContext})
					testutil.FailErr(t, "open OAuth credentials", err)
					client := NewOAuthClient(store, "http://127.0.0.1:1/callback")
					client.network = w.network()
					entry := MCPProviderEntry{ID: "remote", URL: "https://" + w.provider + "/mcp"}

					var page string
					if field == "saved_token_endpoint" {
						testutil.FailErr(t, "save expired sign-in", store.Put(entry.ID, OAuthTokenRecord{
							AccessToken: "old", RefreshToken: "refresh", Expiry: time.Now().Add(-time.Hour), TokenURL: w.base(field) + "/token",
						}))
						_, err = client.RefreshAccessToken(t.Context(), entry)
					} else {
						page, err = w.signIn(t.Context(), client, entry)
					}

					allowed := false
					for _, name := range reachable {
						allowed = allowed || name == kind
					}
					if used := w.reached[w.named] || strings.Contains(page, w.named); used != allowed {
						t.Fatalf("named address used = %t, want %t (err %v)", used, allowed, err)
					}
					if allowed && (err != nil || store.AccessToken(entry.ID) != "access") {
						t.Fatalf("sign-in did not finish: %v", err)
					}
				})
			}
		}
	}
}

func TestSignInUsesPlainHTTPOnlyOnThisComputer(t *testing.T) {
	addrs := map[string]netip.Addr{
		"public.example":   netip.MustParseAddr("93.184.215.14"),
		"private.example":  netip.MustParseAddr("10.9.9.9"),
		"loopback.example": netip.MustParseAddr("127.0.0.1"),
		"other.example":    netip.MustParseAddr("127.0.0.2"),
	}
	w := &signInWorld{addrs: addrs}
	for provider := range addrs {
		route, err := w.network().routeFor(t.Context(), "https://"+provider+"/mcp")
		testutil.FailErr(t, "resolve provider", err)
		for named, addr := range addrs {
			err := route.admit(t.Context(), "http://"+named+"/token")
			want := addrs[provider].IsLoopback() && addr.IsLoopback()
			if got := err == nil; got != want {
				t.Errorf("%s names http://%s: admitted = %t, want %t", provider, named, got, want)
			}
			if _, denied := errors.AsType[*egress.DestinationDeniedError](err); err != nil && !denied {
				t.Errorf("%s names http://%s: %v is not a refused destination", provider, named, err)
			}
		}
		for _, scheme := range []string{"javascript", "file", "ftp", ""} {
			if err := route.admit(t.Context(), scheme+"://"+provider+"/authorize"); err == nil {
				t.Errorf("%s names a %q address: admitted", provider, scheme)
			}
		}
	}
}
