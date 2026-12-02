package httpaction

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestStreamExcludesManagedBodyOptions(t *testing.T) {
	jar, err := cookiejar.New(nil)
	testutil.FailErr(t, "open fixture jar", err)
	for _, tc := range []struct {
		name string
		opts ExchangeOptions
		args map[string]any
	}{
		{name: "decoder", opts: ExchangeOptions{DecodeManagedBody: func([]outboundhttp.Header, []byte, int64) ([]byte, error) { return nil, nil }}},
		{name: "output", opts: ExchangeOptions{Output: &JarOutput{}}},
		{name: "http-jar", opts: ExchangeOptions{Jar: jar}},
		{name: "cookie-jar", args: map[string]any{"cookie_jar": "fixture"}},
		{name: "token-jar", args: map[string]any{"token_jar": "fixture"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.args == nil {
				tc.args = map[string]any{}
			}
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
			defer server.Close()
			tc.args["url"] = server.URL
			tc.args["capability_request"] = loopbackCapability(t, server.URL)
			tc.opts.StreamBody = func(outboundhttp.ResponseHead, io.Reader) error {
				t.Error("invalid options reached the callback")
				return nil
			}
			_, err := Perform(t.Context(), Deps{Boundary: testBoundary()}, tc.args, sessionContext(t.TempDir(), tc.name), tc.opts)
			if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "TOOL_ARGS_INVALID" || hits.Load() != 0 {
				t.Fatal("invalid stream combination was not rejected before dispatch")
			}
		})
	}
}

func TestStreamDecodedEchoAndReleasedByteLimit(t *testing.T) {
	service, _ := managedRequestService(t)
	// Construct the synthetic value in memory. Failures report only counts.
	value := strings.Repeat("Q", 12) + "!"
	meta := hostSecret(t, service, "echo", "Echo", value)
	resolution, err := service.Resolve(t.Context(), map[string]any{"body_text": meta.Reference}, secretcap.ResolveContext{ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(t, "resolve synthetic value", err)
	defer resolution.Finish(t.Context())
	var screen secretcap.EchoScreen
	screen.Add(resolution)
	for _, repetitions := range []int{1, (600 << 10) / len(value)} {
		var encoded bytes.Buffer
		gz := gzip.NewWriter(&encoded)
		_, err := io.WriteString(gz, strings.Repeat(value, repetitions))
		testutil.FailErr(t, "write fixture", err)
		testutil.FailErr(t, "finish coding", gz.Close())
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(encoded.Bytes())
		}))
		t.Cleanup(server.Close)
		args := map[string]any{"url": server.URL, "capability_request": loopbackCapability(t, server.URL)}
		const limit = 1 << 20
		var body []byte
		var readErr error
		calls := 0
		opts := ExchangeOptions{EchoScreen: &screen, StreamBody: func(head outboundhttp.ResponseHead, r io.Reader) error {
			calls++
			if head.Status != http.StatusOK || head.FinalURL != server.URL {
				t.Error("terminal head lost status or URL")
			}
			body, readErr = io.ReadAll(r)
			return nil
		}}
		if repetitions > 1 {
			opts.MaxBodyBytes = limit
		}
		_, err = Perform(t.Context(), Deps{Boundary: testBoundary()}, args, sessionContext(t.TempDir(), "echo"), opts)
		if calls != 1 {
			t.Fatalf("terminal callback count = %d", calls)
		}
		if repetitions == 1 {
			testutil.FailErr(t, "stream response", err)
			testutil.FailErr(t, "read screened bytes", readErr)
			if string(body) != meta.Reference {
				t.Fatal("decoded response did not contain exactly the reference")
			}
			continue
		}
		var tooLarge *outboundhttp.BodyTooLargeError
		reject := toolrejection.AsToolReject(err)
		if !errors.As(readErr, &tooLarge) || tooLarge.Limit != limit || reject == nil || reject.Data["limit_bytes"] != int64(limit) {
			t.Fatal("read and exchange did not both report the released-byte limit")
		}
		want := strings.Repeat(meta.Reference, limit/len(meta.Reference)+1)[:limit]
		if string(body) != want {
			t.Fatalf("expected the first %d screened bytes, got %d bytes", limit, len(body))
		}
	}
}
