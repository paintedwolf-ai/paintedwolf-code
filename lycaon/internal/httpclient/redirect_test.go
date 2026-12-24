package httpclient

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/testutil"
)

// exchangeClients builds the client of every class that exchanges requests with
// the endpoint it names. Downloads follow redirects and carry no credential.
func exchangeClients(t *testing.T) map[egressclass.ID]*http.Client {
	t.Helper()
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
		t.Fatal("no exchange class declared")
	}
	return out
}

// redirecting answers /start with a redirect to target and /within with the
// request it received.
func redirecting(t *testing.T, status int, target func(self string) string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/start", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", target(srv.URL))
		w.WriteHeader(status)
	})
	mux.HandleFunc("/within", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, r.Method+" "+r.Header.Get("X-Api-Key")+" "+string(body))
	})
	return srv
}

// credentialedPost sends a secret in a header and in the body and returns the
// status and body of the answer.
func credentialedPost(t *testing.T, client *http.Client, target string) (status int, answer string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader("refresh_token=secret"))
	testutil.FailErr(t, "build request", err)
	req.Header.Set("X-Api-Key", "secret")
	resp, err := client.Do(req)
	testutil.FailErr(t, "send request", err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	testutil.FailErr(t, "read response", err)
	return resp.StatusCode, string(body)
}

func TestExchangesDoNotFollowARedirectOutOfTheirOrigin(t *testing.T) {
	var reached atomic.Int32
	count := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) })
	other := httptest.NewServer(count)
	t.Cleanup(other.Close)
	secure := httptest.NewTLSServer(count)
	t.Cleanup(secure.Close)

	targets := map[string]func(self string) string{
		"port":   func(string) string { return other.URL + "/within" },
		"scheme": func(self string) string { return strings.Replace(self, "http://", "https://", 1) + "/within" },
		"host":   func(self string) string { return strings.Replace(self, "127.0.0.1", "localhost", 1) + "/within" },
		"all":    func(string) string { return strings.Replace(secure.URL, "127.0.0.1", "localhost", 1) + "/within" },
	}
	statuses := []int{
		http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect,
	}
	for id, client := range exchangeClients(t) {
		for part, target := range targets {
			for _, status := range statuses {
				t.Run(string(id)+"/"+part+"/"+strconv.Itoa(status), func(t *testing.T) {
					srv := redirecting(t, status, target)
					got, _ := credentialedPost(t, client, srv.URL+"/start")
					if got != status {
						t.Fatalf("status = %d, want the redirect itself (%d)", got, status)
					}
				})
			}
		}
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("%d requests reached another origin", n)
	}
}

func TestExchangesFollowARedirectThatKeepsTheRequestInItsOrigin(t *testing.T) {
	for id, client := range exchangeClients(t) {
		for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			t.Run(string(id)+"/"+strconv.Itoa(status), func(t *testing.T) {
				srv := redirecting(t, status, func(self string) string {
					u, err := url.Parse(self)
					testutil.FailErr(t, "parse server url", err)
					return "HTTP://" + u.Host + "/within"
				})
				if _, got := credentialedPost(t, client, srv.URL+"/start"); got != "POST secret refresh_token=secret" {
					t.Fatalf("redirected request arrived as %q", got)
				}
			})
		}
	}
}
