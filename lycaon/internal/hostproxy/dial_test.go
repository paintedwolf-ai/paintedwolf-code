package hostproxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/systemproxy"
	"github.com/lycaon/lycaon/internal/testutil"
)

func directDesktop(t *testing.T) resolver {
	t.Helper()
	clearProxyEnvironment(t)
	return resolver{system: func(context.Context) (systemproxy.Configuration, error) {
		return systemproxy.Configuration{Mode: systemproxy.ModeNone}, nil
	}}
}

func TestConnectPinsNumericDestinationAndContainsCredentialsInProxyHeader(t *testing.T) {
	for _, desktop := range []bool{false, true} {
		t.Run(map[bool]string{false: "environment", true: "desktop"}[desktop], func(t *testing.T) {
			policy := directDesktop(t)
			address := netip.MustParseAddrPort("[2001:db8::123]:443")
			observed := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				observed <- r.Method + " " + r.RequestURI + " " + r.Header.Get("Proxy-Authorization")
				if r.Host != address.String() || r.Header.Get("Authorization") != "" || strings.Contains(r.RequestURI, "secret") {
					t.Error("CONNECT changed the pinned authority or forwarded origin credentials")
				}
				connection, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = connection.Close() }()
				_, _ = io.WriteString(connection, "HTTP/1.1 200 Connection Established\r\n\r\nprebuffered")
			}))
			defer server.Close()
			endpoint, err := url.Parse(server.URL)
			testutil.FailErr(t, "parse proxy fixture", err)
			endpoint.User = url.UserPassword("alice", "proxy-secret")
			if desktop {
				policy = testSystemProxy(t, endpoint.String())
			} else {
				t.Setenv("HTTPS_PROXY", endpoint.String())
			}
			target := mustURL(t, "https://origin-user:origin-secret@approval.invalid/private?token=origin-secret")
			connection, err := policy.dialPinned(t.Context(), target, "tcp", address)
			testutil.FailErr(t, "connect through pinned proxy", err)
			defer func() { _ = connection.Close() }()
			raw, err := io.ReadAll(connection)
			testutil.FailErr(t, "read buffered tunnel bytes", err)
			if string(raw) != "prebuffered" {
				t.Fatalf("tunnel bytes = %q", raw)
			}
			if got := <-observed; got != "CONNECT "+address.String()+" Basic YWxpY2U6cHJveHktc2VjcmV0" {
				t.Fatalf("CONNECT envelope = %q", got)
			}
		})
	}
}

func TestProxyRefusalMalformedReplyAndCancellationNeverDialDirect(t *testing.T) {
	for _, response := range []string{
		"HTTP/1.1 407 Proxy Authentication Required\r\n\r\n",
		"HTTP/1.1 302 Found\r\nLocation: http://other.invalid/\r\n\r\n",
		"not-http\r\n\r\n", "HTTP/1.1 200 OK\r\nX-Large: " + strings.Repeat("s", 17000) + "\r\n\r\n",
	} {
		policy := directDesktop(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			connection, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = connection.Close() }()
			_, _ = io.WriteString(connection, response)
		}))
		endpoint, err := url.Parse(server.URL)
		testutil.FailErr(t, "parse refusal fixture", err)
		endpoint.User = url.UserPassword("alice", "private-secret")
		t.Setenv("HTTPS_PROXY", endpoint.String())
		connection, err := policy.dialPinned(t.Context(), mustURL(t, "https://never-resolve.invalid/"), "tcp", netip.MustParseAddrPort("192.0.2.1:443"))
		if connection != nil || err == nil || strings.Contains(err.Error(), "private-secret") {
			t.Fatalf("proxy refusal = %v, %v", connection, err)
		}
		server.Close()
	}
	policy := directDesktop(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "listen for cancellation", err)
	defer func() { _ = listener.Close() }()
	closed := make(chan struct{})
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = connection.Close(); close(closed) }()
		_, _ = io.Copy(io.Discard, connection)
	}()
	t.Setenv("HTTPS_PROXY", "http://"+listener.Addr().String())
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err = policy.dialPinned(ctx, mustURL(t, "https://approval.invalid/"), "tcp", netip.MustParseAddrPort("192.0.2.1:443"))
	if err == nil {
		t.Fatal("overdue proxy became a direct connection")
	}
	testutil.AwaitClosed(t, "the cancelled proxy connection closes", closed)
}

func TestNoProxyUsesOriginalDestinationAndExplicitPolicyDoesNotReadDesktop(t *testing.T) {
	policy := directDesktop(t)
	policy.system = func(context.Context) (systemproxy.Configuration, error) {
		t.Error("explicit policy read desktop state")
		return systemproxy.Configuration{}, errors.New("unavailable")
	}
	t.Setenv("HTTPS_PROXY", "invalid://proxy-secret")
	t.Setenv("NO_PROXY", "approval.invalid")

	remote := netip.MustParseAddrPort("192.0.2.1:443")
	var dialedNetwork, dialedAddress string
	previousDial := dialDirect
	t.Cleanup(func() { dialDirect = previousDial })
	dialDirect = func(_ context.Context, network, address string) (net.Conn, error) {
		dialedNetwork, dialedAddress = network, address
		client, server := net.Pipe()
		go func() {
			_, _ = io.WriteString(server, "direct")
			_ = server.Close()
		}()
		return client, nil
	}

	connection, err := policy.dialPinned(t.Context(), mustURL(t, "https://approval.invalid/"), "tcp", remote)
	testutil.FailErr(t, "dial explicit exception", err)
	defer func() { _ = connection.Close() }()
	if dialedNetwork != "tcp" || dialedAddress != remote.String() {
		t.Fatalf("direct dial = (%q, %q), want (tcp, %q)", dialedNetwork, dialedAddress, remote.String())
	}
	line, err := bufio.NewReader(connection).ReadString('\n')
	if line != "direct" || !errors.Is(err, io.EOF) {
		t.Fatalf("direct reply = %q, %v", line, err)
	}

	dialedAddress = ""
	if _, err := policy.dialPinned(t.Context(), mustURL(t, "https://other.invalid/"), "tcp", remote); !errors.Is(err, PolicyUnavailable) {
		t.Fatalf("non-exempt target error = %v, want PolicyUnavailable", err)
	}
	if dialedAddress != "" {
		t.Fatalf("non-exempt target dialed direct to %q", dialedAddress)
	}
}

func TestHTTPSProxyRequiresItsOwnValidCertificate(t *testing.T) {
	policy := directDesktop(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("untrusted HTTPS proxy reached CONNECT") }))
	defer server.Close()
	t.Setenv("HTTPS_PROXY", server.URL)
	_, err := policy.dialPinned(t.Context(), mustURL(t, "https://approval.invalid/"), "tcp", netip.MustParseAddrPort("192.0.2.1:443"))
	if !errors.Is(err, ProxyTLS) {
		t.Fatalf("HTTPS proxy trust failure = %v", err)
	}
}
