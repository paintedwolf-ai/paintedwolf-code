package mcp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Codes, refresh tokens and client secrets travel in the body, which net/http
// sends again on a 307 or 308.
func TestTokenRequestsStayAtTheTokenEndpointsOrigin(t *testing.T) {
	grants := map[string]func(ctx context.Context, client *OAuthClient, provider MCPProviderEntry) error{
		"authorization_code": func(ctx context.Context, client *OAuthClient, _ MCPProviderEntry) error {
			return client.Complete(ctx, "remote", "", OAuthCompleteRequest{Code: "code", State: "state"})
		},
		"refresh_token": func(ctx context.Context, client *OAuthClient, provider MCPProviderEntry) error {
			_, err := client.RefreshAccessToken(ctx, provider)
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
				client := NewOAuthClient(store, "")
				client.pending["remote"] = pendingOAuth{
					ProviderID: "remote", State: "state", ClientID: "client", ClientSecret: "secret",
					Verifier: "verifier", TokenURL: endpoint.URL, CreatedAt: time.Now(),
					route: hostRouteFor(t, endpoint.URL),
				}

				if err := exchange(t.Context(), client, MCPProviderEntry{ID: "remote", URL: endpoint.URL + "/mcp"}); err == nil {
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

// hostRouteFor is the route of a sign-in with the provider at providerURL.
func hostRouteFor(t *testing.T, providerURL string) *signInRoute {
	t.Helper()
	route, err := hostOAuthNetwork().routeFor(t.Context(), MCPProviderEntry{ID: "remote", URL: providerURL})
	testutil.FailErr(t, "resolve provider", err)
	return route
}

// signInHost is a documentation address; signInServers answers for it locally.
const signInHost = "https://203.0.113.5"

// signInServers are an MCP endpoint and, on another host, its metadata and
// authorization server. seen holds every request either of them received.
type signInServers struct {
	endpoint *httptest.Server
	client   *http.Client
	mu       sync.Mutex
	seen     []string
	// resources are the resource values of the token requests.
	resources []string
}

func startSignInServers(t *testing.T, endpoint func(self string) http.Handler) *signInServers {
	t.Helper()
	s := &signInServers{}
	record := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dump, _ := httputil.DumpRequest(r, true)
			s.mu.Lock()
			s.seen = append(s.seen, string(dump))
			s.mu.Unlock()
			next.ServeHTTP(w, r)
		})
	}
	var self string
	s.endpoint = httptest.NewServer(record(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		endpoint(self).ServeHTTP(w, r)
	})))
	t.Cleanup(s.endpoint.Close)
	self = s.endpoint.URL

	mux := http.NewServeMux()
	mux.HandleFunc("/resource", func(w http.ResponseWriter, _ *http.Request) {
		answerJSON(w, map[string]any{"resource": self + "/mcp", "authorization_servers": []string{signInHost}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		answerJSON(w, authorizationServer(signInHost))
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"client_id":"client"}`))
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.resources = append(s.resources, r.FormValue("resource"))
		s.mu.Unlock()
		answerJSON(w, map[string]any{"access_token": "access", "refresh_token": "refresh", "token_type": "Bearer", "expires_in": 3600})
	})
	elsewhere := httptest.NewTLSServer(record(mux))
	t.Cleanup(elsewhere.Close)

	roots := x509.NewCertPool()
	roots.AddCert(elsewhere.Certificate())
	s.client = httpclient.Bounded(egressclass.MCPRemoteHTTP, time.Minute)
	transport := s.client.Transport.(*http.Transport)
	transport.Proxy = nil
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com", MinVersion: tls.VersionTLS12}
	local := map[string]string{
		"203.0.113.5:443":                   elsewhere.Listener.Addr().String(),
		s.endpoint.Listener.Addr().String(): s.endpoint.Listener.Addr().String(),
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		target, ok := local[address]
		if !ok {
			return nil, &net.AddrError{Err: "no such host in this test", Addr: address}
		}
		return (&net.Dialer{}).DialContext(ctx, network, target)
	}
	return s
}

// network reaches the servers of this test alone.
func (s *signInServers) network() oauthNetwork {
	return oauthNetwork{
		resolve:    egress.ResolveIPsWithPolicy,
		proxy:      func(*http.Request) (*url.URL, error) { return nil, nil },
		connection: s.client.Transport,
		pinned:     func(*url.URL, []netip.Addr) http.RoundTripper { return s.client.Transport },
	}
}

func authorizationServer(issuer string) map[string]any {
	return map[string]any{
		"issuer":                 issuer,
		"authorization_endpoint": signInHost + "/authorize",
		"token_endpoint":         signInHost + "/token",
		"registration_endpoint":  signInHost + "/register",
	}
}

func answerJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// A person may have put a key in the endpoint's query, a header or the token
// field. No request of a sign-in needs it.
func TestNoSignInRequestCarriesTheKeyOfTheEndpoint(t *testing.T) {
	const key = "key-secret"
	unauthorized := func(challenge string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			if challenge != "" {
				w.Header().Set("WWW-Authenticate", challenge)
			}
			w.WriteHeader(http.StatusUnauthorized)
		}
	}
	toResource := http.RedirectHandler(signInHost+"/resource", http.StatusFound)
	published := map[string]func(self string) http.Handler{
		"metadata named by the challenge": func(self string) http.Handler {
			mux := http.NewServeMux()
			mux.Handle("/mcp", unauthorized(`Bearer resource_metadata="`+self+`/metadata"`))
			mux.Handle("/metadata", toResource)
			return mux
		},
		"metadata at the known address": func(string) http.Handler {
			mux := http.NewServeMux()
			mux.Handle("/mcp", unauthorized(""))
			mux.Handle("/.well-known/oauth-protected-resource/mcp", toResource)
			return mux
		},
		"no metadata": func(self string) http.Handler {
			mux := http.NewServeMux()
			mux.Handle("/mcp", unauthorized(""))
			mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
				answerJSON(w, authorizationServer(self))
			})
			return mux
		},
	}
	for name, endpoint := range published {
		t.Run(name, func(t *testing.T) {
			servers := startSignInServers(t, endpoint)
			store, err := OpenOAuthTokenStore(credentialstore.Slot{Path: t.TempDir() + "/oauth.yaml", Namespace: credentialstore.NamespaceMCPOAuth, Context: oauthRecordContext})
			testutil.FailErr(t, "open OAuth credentials", err)
			client := NewOAuthClient(store, "http://127.0.0.1:1/callback")
			client.network = servers.network()
			entry := MCPProviderEntry{
				ID: "remote", URL: servers.endpoint.URL + "/mcp?api_key=" + key,
				Token: key, Headers: map[string]string{"X-Provider-Key": key},
			}
			started, err := client.Start(t.Context(), entry, "", nil)
			testutil.FailErr(t, "start sign-in", err)
			testutil.FailErr(t, "finish sign-in", client.Complete(t.Context(), "remote", "", OAuthCompleteRequest{Code: "code", State: started.State}))

			// Earlier versions saved the endpoint with its query.
			saved, _ := store.Get("remote")
			saved.Resource = entry.URL
			saved.Expiry = time.Now().Add(-time.Hour)
			testutil.FailErr(t, "expire the sign-in", store.Put("remote", saved))
			_, err = client.RefreshAccessToken(t.Context(), entry)
			testutil.FailErr(t, "refresh", err)

			want := servers.endpoint.URL + "/mcp"
			authorize, err := url.Parse(started.AuthorizeURL)
			testutil.FailErr(t, "parse the authorization address", err)
			if strings.Contains(started.AuthorizeURL, key) || authorize.Query().Get("resource") != want {
				t.Errorf("authorization address = %s, want resource %s and no key", started.AuthorizeURL, want)
			}
			if len(servers.resources) != 2 || servers.resources[0] != want || servers.resources[1] != want {
				t.Errorf("token requests name %q, want %q twice", servers.resources, want)
			}
			for _, request := range servers.seen {
				if strings.Contains(request, key) || strings.Contains(request, "Referer:") {
					t.Errorf("a sign-in request carries the key or the previous address:\n%s", request)
				}
			}
		})
	}
}

func TestAnEndpointThatMovedIsNamed(t *testing.T) {
	servers := startSignInServers(t, func(string) http.Handler {
		mux := http.NewServeMux()
		mux.Handle("/mcp", http.RedirectHandler(signInHost+"/mcp", http.StatusTemporaryRedirect))
		return mux
	})
	entry := MCPProviderEntry{ID: "remote", URL: servers.endpoint.URL + "/mcp", Enabled: true}
	attempts := map[string]func() error{
		"sign in": func() error {
			client := NewOAuthClient(nil, "http://127.0.0.1:1/callback")
			client.network = servers.network()
			_, err := client.Start(t.Context(), entry, "", nil)
			return oauthErr(err)
		},
		"connect": func() error {
			_, err := SDKConnector{HTTPClient: servers.client}.Connect(t.Context(), entry, ConnectOpts{})
			return syncErr(err)
		},
	}
	for name, attempt := range attempts {
		t.Run(name, func(t *testing.T) {
			var failed *AdminError
			if err := attempt(); !errors.As(err, &failed) || failed.Code != CodeEndpointRedirected || failed.Address != signInHost {
				t.Fatalf("err = %v, want a redirect to %s", err, signInHost)
			}
		})
	}
}
