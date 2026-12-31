package curl

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestCurlBashForms(t *testing.T) {
	type seen struct {
		method, query, contentType, accept, agent, encoding, body string
	}
	var mu sync.Mutex
	var last seen
	gzipped := func(text string) []byte {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		_, _ = io.WriteString(w, text)
		_ = w.Close()
		return b.Bytes()
	}
	deflated := func(text string) []byte {
		var b bytes.Buffer
		w := zlib.NewWriter(&b)
		_, _ = io.WriteString(w, text)
		_ = w.Close()
		return b.Bytes()
	}
	server := fixedServer(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		last = seen{method: r.Method, query: r.URL.RawQuery, contentType: r.Header.Get("Content-Type"), accept: r.Header.Get("Accept"), agent: r.Header.Get("User-Agent"), encoding: r.Header.Get("Accept-Encoding"), body: string(data)}
		mu.Unlock()
		stamp(w, "text/plain")
		switch r.URL.Path {
		case "/gzip":
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzipped("unpacked gzip\n"))
		case "/deflate":
			w.Header().Set("Content-Encoding", "deflate")
			_, _ = w.Write(deflated("unpacked deflate\n"))
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = io.WriteString(w, "plain\n")
		}
	})
	h := newHarness(t)
	h.write("doc.json", `{"from":"file"}`)
	cases := []struct {
		name   string
		args   []string
		want   seen
		stdout string
		status int
	}{
		{name: "-f is --fail", args: []string{"-sf", server.URL + "/missing"}, want: seen{method: "GET"}, status: 22},
		{name: "-A sets the user agent", args: []string{"-s", "-A", "probe/2", server.URL}, want: seen{method: "GET", agent: "probe/2"}, stdout: "plain\n"},
		{name: "-H wins over -A", args: []string{"-s", "-A", "probe/2", "-H", "User-Agent: header/1", server.URL}, want: seen{method: "GET", agent: "header/1"}, stdout: "plain\n"},
		{name: "-G moves data into the query", args: []string{"-s", "-G", "-d", "q=a", "--data-urlencode", "r=b c", server.URL + "/find"}, want: seen{method: "GET", query: "q=a&r=b+c"}, stdout: "plain\n"},
		{name: "-G extends an existing query", args: []string{"-s", "--get", "-d", "page=2", server.URL + "/find?sort=asc"}, want: seen{method: "GET", query: "sort=asc&page=2"}, stdout: "plain\n"},
		{name: "--json sets type and accept", args: []string{"-s", "--json", `{"a":1}`, server.URL}, want: seen{method: "POST", contentType: "application/json", accept: "application/json", body: `{"a":1}`}, stdout: "plain\n"},
		{name: "--json concatenates and reads files", args: []string{"-s", "--json", "[", "--json", "@doc.json", "--json", "]", server.URL}, want: seen{method: "POST", contentType: "application/json", accept: "application/json", body: `[{"from":"file"}]`}, stdout: "plain\n"},
		{name: "--json keeps explicit headers", args: []string{"-s", "--json", "{}", "-H", "Accept: text/plain", "-X", "PUT", server.URL}, want: seen{method: "PUT", contentType: "application/json", accept: "text/plain", body: "{}"}, stdout: "plain\n"},
		{name: "--compressed decodes gzip", args: []string{"-s", "--compressed", server.URL + "/gzip"}, want: seen{method: "GET", encoding: "deflate, gzip"}, stdout: "unpacked gzip\n"},
		{name: "--compressed decodes deflate", args: []string{"-s", "--compressed", server.URL + "/deflate"}, want: seen{method: "GET", encoding: "deflate, gzip"}, stdout: "unpacked deflate\n"},
		{name: "--compressed passes identity", args: []string{"-s", "--compressed", server.URL}, want: seen{method: "GET", encoding: "deflate, gzip"}, stdout: "plain\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := h.curl(t.Context(), c.args...)
			if r.result.Status != c.status || r.stdout != c.stdout {
				t.Fatalf("stdout %q status %d err %v", r.stdout, r.result.Status, r.err)
			}
			mu.Lock()
			got := last
			mu.Unlock()
			if c.want.agent == "" {
				got.agent = ""
			}
			if c.want.encoding == "" {
				got.encoding = ""
			}
			if got != c.want {
				t.Fatalf("server saw %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestCurlInsecureRefusesBeforeSending(t *testing.T) {
	var requests int
	var mu sync.Mutex
	server := fixedServer(t, func(http.ResponseWriter, *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
	})
	h := newHarness(t)
	for _, spelling := range []string{"-k", "--insecure", "-sk"} {
		r := h.curl(t.Context(), spelling, server.URL)
		if rejected := toolrejection.AsToolReject(r.err); rejected == nil || rejected.Code != policycode.CommandTlsVerificationRequired {
			t.Fatalf("%s returned %v", spelling, r.err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 0 {
		t.Fatalf("-k sent %d requests", requests)
	}
}

func TestCurlCompressedRefusesUnknownCoding(t *testing.T) {
	server := fixedServer(t, func(w http.ResponseWriter, _ *http.Request) {
		stamp(w, "text/plain")
		w.Header().Set("Content-Encoding", "br")
		_, _ = io.WriteString(w, "opaque")
	})
	h := newHarness(t)
	if r := h.curl(t.Context(), "-sS", "--compressed", server.URL); r.result.Status != 61 || !contains(r.stderr, "curl: (61)") {
		t.Fatalf("unknown coding status %d stderr %q err %v", r.result.Status, r.stderr, r.err)
	}
}

func TestCurlEmptyCodedAndExactResponseLimit(t *testing.T) {
	for _, coding := range []string{"gzip", "deflate"} {
		server := fixedServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Encoding", coding)
			w.Header().Set("Content-Length", "0")
		})
		r := newHarness(t).curl(t.Context(), "-sS", "--compressed", server.URL)
		if r.err != nil || r.result.Status != 0 || r.stdout != "" {
			t.Fatalf("empty %s: exit %d, %d bytes, error %v", coding, r.result.Status, len(r.stdout), r.err)
		}
	}
	for _, size := range []int{10, 11} {
		server := fixedServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, strings.Repeat("x", size))
		})
		h := newHarness(t)
		h.owners.limits["stream_bytes"] = 10
		r := h.curl(t.Context(), "-sS", server.URL)
		if size == 10 {
			if r.err != nil || r.result.Status != 0 || r.stdout != strings.Repeat("x", 10) {
				t.Fatalf("exact size: exit %d, %d bytes, error %v", r.result.Status, len(r.stdout), r.err)
			}
		} else if r.result.Status != 63 || r.stdout != "" {
			t.Fatalf("over size: exit %d, %d bytes, error %v", r.result.Status, len(r.stdout), r.err)
		}
	}
}

func TestCurlSmallMaxTimeAndHeadWithJSON(t *testing.T) {
	t.Run("submillisecond max-time clamps to 1ms instead of 0ms default", func(t *testing.T) {
		small := &invocation{opts: options{url: "http://example.test", maxTime: 500 * time.Microsecond}}
		args, err := small.buildRequestArgs("")
		if err != nil {
			t.Fatalf("buildRequestArgs small maxTime: %v", err)
		}
		if got := args["timeout_ms"]; got != float64(1) {
			t.Fatalf("timeout_ms for 500µs = %v, want 1", got)
		}

		normal := &invocation{opts: options{url: "http://example.test", maxTime: 250 * time.Millisecond}}
		args, err = normal.buildRequestArgs("")
		if err != nil {
			t.Fatalf("buildRequestArgs normal maxTime: %v", err)
		}
		if got := args["timeout_ms"]; got != float64(250) {
			t.Fatalf("timeout_ms for 250ms = %v, want 250", got)
		}

		unset := &invocation{opts: options{url: "http://example.test"}}
		args, err = unset.buildRequestArgs("")
		if err != nil {
			t.Fatalf("buildRequestArgs unset maxTime: %v", err)
		}
		if _, has := args["timeout_ms"]; has {
			t.Fatalf("unset maxTime unexpectedly set timeout_ms = %v", args["timeout_ms"])
		}

		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		slow := fixedServer(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		start := time.Now()
		r := newHarness(t).curl(t.Context(), "-sS", "--max-time", "0.0005", slow.URL)
		if r.result.Status != 28 {
			t.Fatalf("small --max-time status = %d err=%v stderr=%q, want 28", r.result.Status, r.err, r.stderr)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("small --max-time took %v, expected immediate 1ms timeout rather than 30s default", elapsed)
		}
	})

	t.Run("head with json refuses before sending like head with data", func(t *testing.T) {
		var mu sync.Mutex
		requests := 0
		server := fixedServer(t, func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			requests++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		})
		h := newHarness(t)

		dataRef := h.curl(t.Context(), "-I", "-d", "a=1", server.URL)
		dataReject := toolrejection.AsToolReject(dataRef.err)
		if dataReject == nil {
			t.Fatalf("-I -d err = %v, want ToolReject", dataRef.err)
		}
		jsonRef := h.curl(t.Context(), "-I", "--json", `{"a":1}`, server.URL)
		jsonReject := toolrejection.AsToolReject(jsonRef.err)
		if jsonReject == nil || jsonReject.Code != dataReject.Code {
			t.Fatalf("-I --json err = %v, want ToolReject %s", jsonRef.err, dataReject.Code)
		}
		mu.Lock()
		gotAfterRefusal := requests
		mu.Unlock()
		if gotAfterRefusal != 0 {
			t.Fatalf("refused -I --json sent %d requests, want 0", gotAfterRefusal)
		}

		// Control: plain -I without body succeeds.
		okRes := h.curl(t.Context(), "-s", "-I", server.URL)
		if okRes.err != nil || okRes.result.Status != 0 {
			t.Fatalf("plain -I failed: status=%d err=%v", okRes.result.Status, okRes.err)
		}
		mu.Lock()
		gotAfterOK := requests
		mu.Unlock()
		if gotAfterOK != 1 {
			t.Fatalf("plain -I sent %d requests, want 1", gotAfterOK)
		}
	})
}
