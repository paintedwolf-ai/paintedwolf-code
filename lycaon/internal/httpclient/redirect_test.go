package httpclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	plainHost  = "http://example.com"
	secureHost = "https://example.com"
	otherHost  = "http://other.test"
	secret     = "key-secret"
)

var redirectStatuses = []int{
	http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
	http.StatusTemporaryRedirect, http.StatusPermanentRedirect,
}

type arrival struct {
	origin, method, body string
	header               http.Header
	certificate          bool
}

// network stands in for the named hosts with local servers. /start answers with
// the redirect its query asks for; every other path records what arrived.
type network struct {
	t           *testing.T
	servers     map[string]string
	roots       *x509.CertPool
	certificate tls.Certificate

	mu       sync.Mutex
	dialed   []string
	arrivals []arrival
}

func startNetwork(t *testing.T) *network {
	t.Helper()
	n := &network{t: t, servers: map[string]string{}, roots: x509.NewCertPool()}
	for _, origin := range []string{plainHost, otherHost} {
		srv := httptest.NewServer(n.answer(origin))
		t.Cleanup(srv.Close)
		n.servers[dialAddress(origin)] = srv.Listener.Addr().String()
	}
	srv := httptest.NewUnstartedServer(n.answer(secureHost))
	srv.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	n.servers[dialAddress(secureHost)] = srv.Listener.Addr().String()
	n.roots.AddCert(srv.Certificate())
	n.certificate = srv.TLS.Certificates[0]
	return n
}

func dialAddress(origin string) string {
	u, _ := url.Parse(origin)
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func (n *network) answer(origin string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			status, _ := strconv.Atoi(r.URL.Query().Get("status"))
			w.Header().Set("Location", r.URL.Query().Get("to"))
			w.WriteHeader(status)
			return
		}
		body, _ := io.ReadAll(r.Body)
		n.mu.Lock()
		defer n.mu.Unlock()
		n.arrivals = append(n.arrivals, arrival{
			origin: origin, method: r.Method, body: string(body), header: r.Header.Clone(),
			certificate: r.TLS != nil && len(r.TLS.PeerCertificates) > 0,
		})
	})
}

// attach sends the transport's connections to the local servers and refuses any
// other address.
func (n *network) attach(tr *http.Transport) {
	tr.Proxy = nil
	tr.TLSClientConfig = &tls.Config{
		RootCAs: n.roots, Certificates: []tls.Certificate{n.certificate}, MinVersion: tls.VersionTLS12,
	}
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		n.mu.Lock()
		n.dialed = append(n.dialed, address)
		n.mu.Unlock()
		local, ok := n.servers[strings.ToLower(address)]
		if !ok {
			return nil, &net.AddrError{Err: "no such host in this test", Addr: address}
		}
		return (&net.Dialer{}).DialContext(ctx, network, local)
	}
}

func (n *network) taken() (dialed []string, arrivals []arrival) {
	n.mu.Lock()
	defer n.mu.Unlock()
	dialed, arrivals = n.dialed, n.arrivals
	n.dialed, n.arrivals = nil, nil
	return dialed, arrivals
}

func startURL(origin string, status int, target string) string {
	query := url.Values{"status": {strconv.Itoa(status)}, "to": {target}, "api_key": {secret}}
	return origin + "/start?" + query.Encode()
}

// send makes a request with a key in a header, the query and the body.
func (n *network) send(client *http.Client, method, target string) error {
	n.t.Helper()
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader("refresh_token=" + secret)
	}
	req, err := http.NewRequestWithContext(n.t.Context(), method, target, body)
	testutil.FailErr(n.t, "build request", err)
	req.Header.Set("X-Api-Key", secret)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

// exchangeClients builds the client of every class that exchanges requests with
// the endpoint it names.
func (n *network) exchangeClients() map[egressclass.ID]*http.Client {
	n.t.Helper()
	out := map[egressclass.ID]*http.Client{}
	for _, class := range egressclass.All() {
		switch class.Transport {
		case egressclass.HTTPBounded:
			out[class.ID] = Bounded(class.ID, time.Minute)
		case egressclass.HTTPStreaming:
			out[class.ID] = Streaming(class.ID)
		case egressclass.HTTPDownload, egressclass.GitCLI:
		}
	}
	if len(out) == 0 {
		n.t.Fatal("no exchange class declared")
	}
	for _, client := range out {
		n.attach(client.Transport.(*http.Transport))
	}
	return out
}

func requireRefused(t *testing.T, err error, status int, address string) {
	t.Helper()
	refused, ok := AsRedirectRefused(err)
	if !ok {
		t.Fatalf("err = %v, want a refused redirect", err)
	}
	if refused.Status != status || refused.Address != address {
		t.Fatalf("refused = %+v, want status %d and address %q", refused, status, address)
	}
	if strings.Contains(refused.Error(), secret) {
		t.Fatalf("the refusal repeats the key: %v", refused)
	}
	if Unreachable(err) {
		t.Fatal("a refused redirect counts as an unreachable host")
	}
}

func TestExchangesRefuseARedirectOutOfTheirOrigin(t *testing.T) {
	n := startNetwork(t)
	cases := map[string]struct{ from, to, address string }{
		"port":                 {plainHost, "http://example.com:8080", "http://example.com:8080"},
		"host":                 {plainHost, otherHost, otherHost},
		"downgrade":            {secureHost, plainHost, plainHost},
		"https on other port":  {plainHost, "https://example.com:8443", "https://example.com:8443"},
		"https on other host":  {plainHost, "https://other.test", "https://other.test"},
		"another user's login": {plainHost, "http://someone:else@example.com", ""},
	}
	for id, client := range n.exchangeClients() {
		for name, tc := range cases {
			for _, status := range redirectStatuses {
				for _, method := range []string{http.MethodGet, http.MethodPost} {
					t.Run(strings.Join([]string{string(id), name, method, strconv.Itoa(status)}, "/"), func(t *testing.T) {
						client.CloseIdleConnections()
						n.taken()
						err := n.send(client, method, startURL(tc.from, status, tc.to+"/within?api_key="+secret))
						requireRefused(t, err, status, tc.address)
						dialed, arrivals := n.taken()
						if len(arrivals) != 0 || slices.ContainsFunc(dialed, func(a string) bool { return a != dialAddress(tc.from) }) {
							t.Fatalf("the request went on: connections %v, arrivals %+v", dialed, arrivals)
						}
					})
				}
			}
		}
	}
}

func TestExchangesFollowARedirectThatKeepsTheRequestWithItsHost(t *testing.T) {
	n := startNetwork(t)
	cases := map[string]struct{ from, to, arrives string }{
		"same origin":    {plainHost, "HTTP://EXAMPLE.com:80", plainHost},
		"moved to https": {plainHost, secureHost, secureHost},
	}
	for id, client := range n.exchangeClients() {
		for name, tc := range cases {
			for _, status := range redirectStatuses {
				for _, method := range []string{http.MethodGet, http.MethodPost} {
					t.Run(strings.Join([]string{string(id), name, method, strconv.Itoa(status)}, "/"), func(t *testing.T) {
						n.taken()
						err := n.send(client, method, startURL(tc.from, status, tc.to+"/within"))
						if method == http.MethodPost && status < http.StatusTemporaryRedirect {
							address := ""
							if tc.arrives != tc.from {
								address = tc.arrives
							}
							requireRefused(t, err, status, address)
							return
						}
						testutil.FailErr(t, "send request", err)
						_, arrivals := n.taken()
						if len(arrivals) != 1 {
							t.Fatalf("arrivals = %+v, want one", arrivals)
						}
						got := arrivals[0]
						if got.origin != tc.arrives || got.method != method || got.header.Get("X-Api-Key") != secret ||
							method == http.MethodPost && got.body != "refresh_token="+secret ||
							got.certificate != (tc.arrives == secureHost) {
							t.Fatalf("redirected request arrived as %+v", got)
						}
						if referer := got.header.Get("Referer"); referer != "" {
							t.Fatalf("the previous address went along: %s", referer)
						}
					})
				}
			}
		}
	}
}

func TestExchangesStopARedirectLoop(t *testing.T) {
	n := startNetwork(t)
	loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(loop.Close)
	n.servers[dialAddress(plainHost)] = loop.Listener.Addr().String()
	for _, client := range n.exchangeClients() {
		requireRefused(t, n.send(client, http.MethodGet, plainHost+"/loop"), http.StatusTemporaryRedirect, "")
	}
}

// A download and a metadata read may move to another host. Neither tells it the
// address it came from, and a download takes no header that could name a person.
func TestFollowingClientsLeaveTheAddressBehind(t *testing.T) {
	n := startNetwork(t)
	var downloads egressclass.ID
	for _, class := range egressclass.All() {
		if class.Transport == egressclass.HTTPDownload {
			downloads = class.ID
		}
	}
	download := Download(downloads)
	n.attach(download.Transport.(*stallTransport).base.(*http.Transport))
	var exchange *http.Client
	for _, client := range n.exchangeClients() {
		exchange = client
	}
	clients := map[string]*http.Client{"download": download, "following": Following(exchange)}
	for name, client := range clients {
		for hops, target := range map[string]string{
			"one hop":  otherHost + "/within",
			"two hops": startURL(otherHost, http.StatusFound, otherHost+"/within"),
		} {
			t.Run(name+"/"+hops, func(t *testing.T) {
				n.taken()
				testutil.FailErr(t, "send request", n.send(client, http.MethodGet, startURL(plainHost, http.StatusFound, target)))
				_, arrivals := n.taken()
				if len(arrivals) != 1 || arrivals[0].origin != otherHost {
					t.Fatalf("arrivals = %+v, want one at the other host", arrivals)
				}
				got := arrivals[0].header
				if got.Get("Referer") != "" || name == "download" && got.Get("X-Api-Key") != "" {
					t.Fatalf("headers at the other host = %v", got)
				}
			})
		}
	}
}
