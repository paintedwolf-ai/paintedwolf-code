package observability

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCaptureResponseWriterBoundsAndRedaction(t *testing.T) {
	t.Run("negative: withheld, streaming, oversized, and secret-bearing responses do not leak", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "http-debug.jsonl")
		prevLog := httpDebug
		logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		testutil.FailErr(t, "open debug log", err)
		httpDebug = &jsonlDebugLog{file: logFile, path: logPath}
		httpDebugOnce.Do(func() {})
		t.Cleanup(func() {
			_ = logFile.Close()
			httpDebug = prevLog
		})

		// 1. Withheld credential route: client receives body, debug writer buffers zero bytes and logs placeholder.
		recWithheld := httptest.NewRecorder()
		crwWithheld := newCaptureResponseWriter(recWithheld, 1024, false, true)
		secretPayload := `{"access_token":"secret-bearer-token-999"}`
		_, err = crwWithheld.Write([]byte(secretPayload))
		testutil.FailErr(t, "write withheld", err)
		if recWithheld.Body.String() != secretPayload {
			t.Fatalf("client body = %q, want %q", recWithheld.Body.String(), secretPayload)
		}
		if crwWithheld.body.Len() != 0 {
			t.Fatalf("withheld writer buffered %d bytes, want 0", crwWithheld.body.Len())
		}
		reqWithheld := httptest.NewRequest(http.MethodPost, "/v1/auth/token?api_key=query-secret-123", nil)
		logHTTPExchange(reqWithheld, crwWithheld, "", 0, false, time.Now().UTC())

		// 2. Streaming route: debug writer buffers zero bytes.
		recStream := httptest.NewRecorder()
		crwStream := newCaptureResponseWriter(recStream, 1024, true, false)
		_, err = crwStream.Write([]byte("data: event-1\n\n"))
		testutil.FailErr(t, "write stream", err)
		if crwStream.body.Len() != 0 {
			t.Fatalf("stream writer buffered %d bytes, want 0", crwStream.body.Len())
		}

		// 3. Oversized response: buffered bytes capped strictly at captureMax, truncated=true, log withholds body.
		const capMax = 16
		recBig := httptest.NewRecorder()
		crwBig := newCaptureResponseWriter(recBig, capMax, false, false)
		bigPayload := strings.Repeat("S", capMax+32)
		_, err = crwBig.Write([]byte(bigPayload))
		testutil.FailErr(t, "write oversized", err)
		if crwBig.body.Len() != capMax || !crwBig.truncated {
			t.Fatalf("oversized capture len=%d truncated=%t, want len=%d truncated=true", crwBig.body.Len(), crwBig.truncated, capMax)
		}
		if recBig.Body.String() != bigPayload {
			t.Fatalf("client did not receive full oversized body: len=%d", recBig.Body.Len())
		}
		reqBig := httptest.NewRequest(http.MethodGet, "/v1/items", nil)
		logHTTPExchange(reqBig, crwBig, "", 0, false, time.Now().UTC())

		// 4. Secret JSON field on ordinary route: redacted in debug log.
		recSecret := httptest.NewRecorder()
		crwSecret := newCaptureResponseWriter(recSecret, 1024, false, false)
		_, err = crwSecret.Write([]byte(`{"api_key":"sk-live-secret-xyz","ok":true}`))
		testutil.FailErr(t, "write json secret", err)
		reqSecret := httptest.NewRequest(http.MethodGet, "/v1/settings?token=url-secret-xyz", nil)
		logHTTPExchange(reqSecret, crwSecret, "", 0, false, time.Now().UTC())

		raw, err := os.ReadFile(logPath)
		testutil.FailErr(t, "read debug log", err)
		text := string(raw)
		for _, leaked := range []string{"secret-bearer-token-999", "query-secret-123", "sk-live-secret-xyz", "url-secret-xyz", bigPayload} {
			if strings.Contains(text, leaked) {
				t.Fatalf("debug log leaked sensitive/oversized content %q:\n%s", leaked, text)
			}
		}
		if !strings.Contains(text, withheldResponseBody) || !strings.Contains(text, oversizeCaptureBody) {
			t.Fatalf("debug log missing withheld/oversize placeholders:\n%s", text)
		}
	})

	t.Run("positive: ordinary small JSON response passes through and logs intact", func(t *testing.T) {
		rec := httptest.NewRecorder()
		crw := newCaptureResponseWriter(rec, 1024, false, false)
		payload := `{"status":"ok","count":3}`
		n, err := crw.Write([]byte(payload))
		testutil.FailErr(t, "write ordinary", err)
		if n != len(payload) || crw.truncated || crw.body.String() != payload || rec.Body.String() != payload {
			t.Fatalf("ordinary capture n=%d truncated=%t body=%q client=%q", n, crw.truncated, crw.body.String(), rec.Body.String())
		}
	})
}

func TestPerformanceResponseWriterBodyFreeAndOutcomeBounds(t *testing.T) {
	t.Run("negative: middleware records body-free metrics without leaking response/query secrets", func(t *testing.T) {
		dir := t.TempDir()
		prevPerf := perfLog
		logPath := filepath.Join(dir, "perf.jsonl")
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		testutil.FailErr(t, "open perf log", err)
		perfLog = &jsonlDebugLog{file: f, path: logPath}
		perfOnce.Do(func() {})
		t.Cleanup(func() {
			_ = f.Close()
			perfLog = prevPerf
		})

		router := chi.NewRouter()
		router.Use(PerformanceHTTPMiddleware())
		router.Get("/v1/secret", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			w.WriteHeader(http.StatusOK) // second WriteHeader must be ignored
			_, _ = w.Write([]byte(`{"token":"sk-perf-must-not-appear"}`))
		})

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/secret?api_key=perf-query-secret", nil)
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		raw, err := os.ReadFile(logPath)
		testutil.FailErr(t, "read perf log", err)
		text := string(raw)
		for _, secret := range []string{"sk-perf-must-not-appear", "perf-query-secret"} {
			if strings.Contains(text, secret) {
				t.Fatalf("perf log leaked %q:\n%s", secret, text)
			}
		}
		var entry map[string]any
		testutil.FailErr(t, "unmarshal perf entry", json.Unmarshal([]byte(strings.TrimSpace(text)), &entry))
		if entry["outcome"] != "rejected" {
			t.Fatalf("outcome = %v, want rejected", entry["outcome"])
		}
	})

	t.Run("positive: 200 OK response bytes pass through untouched and record first_byte", func(t *testing.T) {
		rec := httptest.NewRecorder()
		w := &performanceResponseWriter{ResponseWriter: rec, status: http.StatusOK}
		payload := []byte(`{"ok":true}`)
		n, err := w.Write(payload)
		testutil.FailErr(t, "write", err)
		if n != len(payload) || rec.Body.String() != string(payload) || w.firstWrite.IsZero() || w.status != http.StatusOK {
			t.Fatalf("unexpected writer state: n=%d body=%q firstWrite=%v status=%d", n, rec.Body.String(), w.firstWrite, w.status)
		}
	})
}
