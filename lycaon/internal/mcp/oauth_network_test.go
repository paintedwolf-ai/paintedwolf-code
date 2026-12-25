package mcp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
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
	// proxied sends the provider's requests through a proxy, which looks names up.
	proxied bool
}

func (w *signInWorld) base(field string) string {
	if field == w.names {
		return "https://" + w.named
	}
	return "https://" + w.provider
}

func (w *signInWorld) network() oauthNetwork {
	transport := handlerTransport(func(rw http.ResponseWriter, r *http.Request) {
		w.reached[r.URL.Hostname()] = true
		w.serve(rw, r)
	})
	return oauthNetwork{
		resolve: func(_ context.Context, host string, allow func(netip.Addr) bool) ([]netip.Addr, error) {
			addr, ok := w.addrs[host]
			if !ok {
				return nil, &egress.DestinationDeniedError{Reason: "blocked: " + host, Cause: &net.DNSError{Name: host, IsNotFound: true}}
			}
			if !allow(addr) {
				return nil, &egress.DestinationDeniedError{Reason: "blocked: " + host}
			}
			return []netip.Addr{addr}, nil
		},
		proxy: func(*http.Request) (*url.URL, error) {
			if w.proxied {
				return &url.URL{Scheme: "http", Host: "proxy.example:3128"}, nil
			}
			return nil, nil
		},
		connection: transport,
		pinned:     func(*url.URL, []netip.Addr) http.RoundTripper { return transport },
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

// A server may send a sign-in as far away as it is itself, or farther, and never
// nearer, unless the person allows that address.
func TestSignInReachesOnlyAddressesTheProviderMayName(t *testing.T) {
	addrs := map[string]string{
		"public":      "93.184.215.14",
		"private":     "10.9.9.9",
		"loopback":    "127.0.0.2",
		"link_local":  "169.254.169.254",
		"unspecified": "0.0.0.0",
		"mapped":      "::ffff:127.0.0.1",
		"unknown":     "",
	}
	mayName := map[string][]string{
		"public":   {"public"},
		"private":  {"public", "private"},
		"loopback": {"public", "private", "loopback", "mapped"},
		// Only the proxy can look up this provider's name.
		"proxied": {"public"},
	}
	fields := []string{
		"resource_metadata", "metadata_redirect", "authorization_server",
		"authorization_endpoint", "token_endpoint", "registration_endpoint", "saved_token_endpoint",
	}
	for position, reachable := range mayName {
		for kind, addr := range addrs {
			for _, field := range fields {
				for _, permitted := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/permitted=%t", position, kind, field, permitted), func(t *testing.T) {
						w := &signInWorld{
							provider: "provider.example", names: field, named: "named.example", reached: map[string]bool{},
							addrs: map[string]netip.Addr{}, proxied: position == "proxied",
						}
						if !w.proxied {
							w.addrs[w.provider] = netip.MustParseAddr(addrs[position])
						}
						if addr != "" {
							w.addrs[w.named] = netip.MustParseAddr(addr)
						}
						entry := MCPProviderEntry{ID: "remote", URL: "https://" + w.provider + "/mcp"}
						if permitted {
							entry.SignInAddresses = []string{"https://" + w.named}
						}
						checkNamedAddress(t, w, entry, kind, permitted || slices.Contains(reachable, kind))
					})
				}
			}
		}
	}
}

func checkNamedAddress(t *testing.T, w *signInWorld, entry MCPProviderEntry, kind string, allowed bool) {
	t.Helper()
	store, err := OpenOAuthTokenStore(credentialstore.Slot{Path: t.TempDir() + "/oauth.yaml", Namespace: credentialstore.NamespaceMCPOAuth, Context: oauthRecordContext})
	testutil.FailErr(t, "open OAuth credentials", err)
	client := NewOAuthClient(store, "http://127.0.0.1:1/callback")
	client.network = w.network()

	var page string
	if w.names == "saved_token_endpoint" {
		testutil.FailErr(t, "save expired sign-in", store.Put(entry.ID, OAuthTokenRecord{
			AccessToken: "old", RefreshToken: "refresh", Expiry: time.Now().Add(-time.Hour), TokenURL: w.base(w.names) + "/token",
		}))
		_, err = client.RefreshAccessToken(t.Context(), entry)
	} else {
		page, err = w.signIn(t.Context(), client, entry)
	}

	if used := w.reached[w.named] || strings.Contains(page, w.named); used != allowed {
		t.Fatalf("named address used = %t, want %t (err %v)", used, allowed, err)
	}
	if err == nil {
		// Refused metadata still leaves the provider's own.
		if store.AccessToken(entry.ID) != "access" {
			t.Fatal("sign-in did not finish")
		}
		return
	}
	if allowed {
		t.Fatalf("sign-in did not finish: %v", err)
	}
	want := CodeSignInAddressRefused
	if kind == "unknown" {
		want = CodeSignInAddressUnknown
	}
	for name, shown := range map[string]error{"sign-in": oauthErr(err), "provider row": SyncFailure(err)} {
		if failed, ok := errors.AsType[*AdminError](shown); !ok || failed.Code != want || failed.Address != "https://"+w.named {
			t.Errorf("%s failure = %v, want %s with the refused address", name, shown, want)
		}
	}
	if w.names == "saved_token_endpoint" {
		if kept, ok := store.Get(entry.ID); !ok || kept.RefreshToken != "refresh" {
			t.Error("the saved sign-in was lost")
		}
	}
}

// Behind a proxy that alone can look names up, the provider's own host is reached
// through it, as the MCP connection is.
func TestSignInReachesItsProviderThroughTheProxy(t *testing.T) {
	w := &signInWorld{provider: "provider.example", reached: map[string]bool{}}
	provider := httptest.NewTLSServer(http.HandlerFunc(w.serve))
	t.Cleanup(provider.Close)
	var tunnels []string
	var mu sync.Mutex
	proxy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tunnels = append(tunnels, r.Method+" "+r.Host)
		mu.Unlock()
		upstream, err := net.Dial("tcp", provider.Listener.Addr().String())
		if err != nil {
			rw.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = upstream.Close() }()
		conn, buffered, err := http.NewResponseController(rw).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() {
			_, _ = io.Copy(upstream, buffered)
			_ = upstream.Close()
		}()
		_, _ = io.Copy(conn, upstream)
	}))
	t.Cleanup(proxy.Close)
	for _, name := range []string{"NO_PROXY", "no_proxy", "https_proxy"} {
		t.Setenv(name, "")
	}
	t.Setenv("HTTPS_PROXY", proxy.URL)

	network := hostOAuthNetwork()
	roots := x509.NewCertPool()
	roots.AddCert(provider.Certificate())
	transport := network.connection.(*http.Transport)
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com", MinVersion: tls.VersionTLS12}
	t.Cleanup(transport.CloseIdleConnections)
	network.resolve = func(_ context.Context, host string, _ func(netip.Addr) bool) ([]netip.Addr, error) {
		t.Errorf("%s was looked up on this computer", host)
		return nil, &egress.DestinationDeniedError{Reason: "blocked: " + host, Cause: &net.DNSError{Name: host, IsNotFound: true}}
	}

	store, err := OpenOAuthTokenStore(credentialstore.Slot{Path: t.TempDir() + "/oauth.yaml", Namespace: credentialstore.NamespaceMCPOAuth, Context: oauthRecordContext})
	testutil.FailErr(t, "open OAuth credentials", err)
	client := NewOAuthClient(store, "http://127.0.0.1:1/callback")
	client.network = network
	entry := MCPProviderEntry{ID: "remote", URL: "https://" + w.provider + "/mcp"}
	_, err = w.signIn(t.Context(), client, entry)
	testutil.FailErr(t, "sign in", err)

	saved, _ := store.Get(entry.ID)
	saved.RefreshToken, saved.Expiry = "refresh", time.Now().Add(-time.Hour)
	testutil.FailErr(t, "expire the sign-in", store.Put(entry.ID, saved))
	_, err = client.RefreshAccessToken(t.Context(), entry)
	testutil.FailErr(t, "refresh", err)

	mu.Lock()
	defer mu.Unlock()
	if len(tunnels) == 0 {
		t.Error("nothing went through the proxy")
	}
	for _, tunnel := range tunnels {
		if tunnel != "CONNECT provider.example:443" {
			t.Errorf("proxy request = %q", tunnel)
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
		route, err := w.network().routeFor(t.Context(), MCPProviderEntry{ID: "remote", URL: "https://" + provider + "/mcp"})
		testutil.FailErr(t, "resolve provider", err)
		for named, addr := range addrs {
			err := route.admit(t.Context(), "http://"+named+"/token")
			want := addrs[provider].IsLoopback() && addr.IsLoopback()
			if got := err == nil; got != want {
				t.Errorf("%s names http://%s: admitted = %t, want %t", provider, named, got, want)
			}
			if _, denied := errors.AsType[*SignInAddressError](err); err != nil && !denied {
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
