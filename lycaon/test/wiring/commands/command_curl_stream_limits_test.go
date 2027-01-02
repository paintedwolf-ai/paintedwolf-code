package commands

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Drive the installed stream_bytes budget through command, curl, and the
// receipt. Flushing the headers makes the boundary depend on bytes read.
func TestCommandCurlCodedEmptyAndStreamLimit(t *testing.T) {
	const streamLimit = 64 << 20
	block := bytes.Repeat([]byte{'x'}, 32<<10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		if path == "gzip" || path == "deflate" {
			w.Header().Set("Content-Encoding", path)
			w.Header().Set("Content-Length", "0")
			return
		}
		size := streamLimit
		if path == "over" {
			size++
		}
		w.(http.Flusher).Flush()
		for size > 0 {
			n, err := w.Write(block[:min(size, len(block))])
			if err != nil {
				return
			}
			size -= n
		}
	}))
	defer server.Close()
	target, err := url.Parse(server.URL)
	testutil.FailErr(t, "parse receiver", err)
	port, err := strconv.ParseUint(target.Port(), 10, 16)
	testutil.FailErr(t, "parse port", err)
	p := newProgramHost(t)
	for _, tc := range []struct {
		path, flags, pipe, want string
		status                  int
	}{
		{"gzip", "--compressed", "", "", 0},
		{"deflate", "--compressed", "", "", 0},
		{"exact", "", " | wc -c", strconv.Itoa(streamLimit), 0},
		{"over", "", "", "", 63},
	} {
		t.Run(tc.path, func(t *testing.T) {
			s := p.program(t, "curl -sS "+tc.flags+" '"+server.URL+"/"+tc.path+"'"+tc.pipe, "")
			if !grantLoopbackConnect(s.h, s.session, []uint16{uint16(port)}, "curl-stream") {
				t.Fatal("listener grant failed")
			}
			testutil.FailErr(t, "run curl", s.prompt(t.Context()))
			r := s.outcome(t, "program-1")
			if r.Status != tc.status || strings.TrimSpace(r.Stdout) != tc.want {
				t.Fatalf("curl exited %d with %d output bytes, expected exit %d and %q", r.Status, len(r.Stdout), tc.status, tc.want)
			}
		})
	}
}

// A reader that stops early ends curl without an error, and the request that
// was answered still counts.
func TestCommandCurlReaderStopsEarly(t *testing.T) {
	line := strings.Repeat("x", 1023) + "\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat(line, 1<<10))
	}))
	defer server.Close()
	target, err := url.Parse(server.URL)
	testutil.FailErr(t, "parse receiver", err)
	port, err := strconv.ParseUint(target.Port(), 10, 16)
	testutil.FailErr(t, "parse port", err)
	s := newProgramHost(t).program(t, "curl -sS -X DELETE '"+server.URL+"/item' | head -n 1", "")
	if !grantLoopbackConnect(s.h, s.session, []uint16{uint16(port)}, "curl-reader") {
		t.Fatal("listener grant failed")
	}
	testutil.FailErr(t, "run curl", s.prompt(t.Context()))
	r := s.outcome(t, "program-1")
	if r.Status != 0 || r.Stdout != line || r.CompletedEffects != 1 || r.UncertainEffects != 0 {
		t.Fatalf("status %d, %d bytes, completed %d, uncertain %d: %s", r.Status, len(r.Stdout), r.CompletedEffects, r.UncertainEffects, r.Stderr)
	}
}
