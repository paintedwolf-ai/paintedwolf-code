package modelstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/testutil"
)

func fastModelStoreRetry() *httpclient.RetryPolicy {
	p := httpclient.DefaultDownloadRetry()
	p.Sleep = func(context.Context, time.Duration) error { return nil }
	return &p
}

func TestDownloadResumesViaRangeAndRecoversFromTransientErrors(t *testing.T) {
	s, _, signed := bundleFixture(t)
	pin, raw := pinnedBundle(t, signed)
	const payload = "weights"
	var manifestCalls, payloadCalls atomic.Int32
	var sawRange atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "manifest.json":
			if manifestCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write(raw)
		case signed.Manifest.Artifact.Name:
			switch payloadCalls.Add(1) {
			case 1:
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
			case 2:
				w.Header().Set("Content-Length", "7")
				_, _ = w.Write([]byte(payload[:3]))
			default:
				if r.Header.Get("Range") != "bytes=3-" {
					t.Errorf("Range = %q, want bytes=3-", r.Header.Get("Range"))
				} else {
					sawRange.Store(true)
				}
				w.Header().Set("Content-Range", "bytes 3-6/7")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte(payload[3:]))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var lastDone, lastTotal int64
	err := s.download(t.Context(), modelBucket{base: srv.URL, client: srv.Client(), retry: fastModelStoreRetry()}, pin, func(done, total int64) {
		if done < lastDone {
			t.Errorf("progress regressed: %d -> %d", lastDone, done)
		}
		lastDone, lastTotal = done, total
	})
	testutil.FailErr(t, "download with retry and range resume", err)
	if manifestCalls.Load() != 2 || payloadCalls.Load() != 3 || !sawRange.Load() {
		t.Fatalf("manifestCalls=%d payloadCalls=%d sawRange=%v", manifestCalls.Load(), payloadCalls.Load(), sawRange.Load())
	}
	if lastDone != int64(len(payload)) || lastTotal != pin.TotalBytes {
		t.Fatalf("progress=%d/%d, want %d/%d", lastDone, lastTotal, len(payload), pin.TotalBytes)
	}
	if s.Status(pin.Model, pin.Device).State != StateReady {
		t.Fatal("model not ready after resumed download")
	}
}

func TestDownloadResumedHandlesIgnoredRange200OK(t *testing.T) {
	s, _, signed := bundleFixture(t)
	pin, raw := pinnedBundle(t, signed)
	const payload = "weights"
	var payloadCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "manifest.json":
			_, _ = w.Write(raw)
		case signed.Manifest.Artifact.Name:
			if payloadCalls.Add(1) == 1 {
				w.Header().Set("Content-Length", "7")
				_, _ = w.Write([]byte(payload[:3]))
				return
			}
			// Server ignores Range: bytes=3- and returns full 200 OK body.
			if r.Header.Get("Range") != "bytes=3-" {
				t.Errorf("Range = %q, want bytes=3-", r.Header.Get("Range"))
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(payload))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var lastDone int64
	err := s.download(t.Context(), modelBucket{base: srv.URL, client: srv.Client(), retry: fastModelStoreRetry()}, pin, func(done, _ int64) {
		if done < lastDone {
			t.Errorf("progress regressed on 200 restart: %d -> %d", lastDone, done)
		}
		lastDone = done
	})
	testutil.FailErr(t, "download with ignored Range 200 OK", err)
	if payloadCalls.Load() != 2 || lastDone != int64(len(payload)) {
		t.Fatalf("payloadCalls=%d lastDone=%d", payloadCalls.Load(), lastDone)
	}
	if s.Status(pin.Model, pin.Device).State != StateReady {
		t.Fatal("model not ready after 200 OK restart")
	}
}

func TestDownloadResumesInterruptedUnknownLengthStream(t *testing.T) {
	s, _, signed := bundleFixture(t)
	pin, raw := pinnedBundle(t, signed)
	const payload = "weights"
	var payloadCalls atomic.Int32
	var sawRange atomic.Bool

	transport := bucketTransport(func(req *http.Request) (*http.Response, error) {
		resp := &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Header: make(http.Header)}
		switch filepath.Base(req.URL.Path) {
		case "manifest.json":
			resp.Body = io.NopCloser(bytes.NewReader(raw))
		case signed.Manifest.Artifact.Name:
			if payloadCalls.Add(1) == 1 {
				// Unknown-length response that ends cleanly after a prefix.
				resp.Body = io.NopCloser(strings.NewReader(payload[:3]))
				return resp, nil
			}
			if req.Header.Get("Range") != "bytes=3-" {
				t.Errorf("Range = %q, want bytes=3-", req.Header.Get("Range"))
			} else {
				sawRange.Store(true)
			}
			resp.StatusCode = http.StatusPartialContent
			resp.Header.Set("Content-Range", "bytes 3-6/7")
			resp.Body = io.NopCloser(strings.NewReader(payload[3:]))
		default:
			resp.StatusCode = http.StatusNotFound
			resp.Body = http.NoBody
		}
		return resp, nil
	})

	var lastDone, lastTotal int64
	err := s.download(t.Context(), modelBucket{base: "https://example.test", client: &http.Client{Transport: transport}, retry: fastModelStoreRetry()}, pin, func(done, total int64) {
		if done < lastDone {
			t.Errorf("progress regressed: %d -> %d", lastDone, done)
		}
		lastDone, lastTotal = done, total
	})
	testutil.FailErr(t, "download unknown-length short read recovery", err)
	if payloadCalls.Load() != 2 || !sawRange.Load() {
		t.Fatalf("payloadCalls=%d sawRange=%v, want 2 and true", payloadCalls.Load(), sawRange.Load())
	}
	if lastDone != int64(len(payload)) || lastTotal != pin.TotalBytes {
		t.Fatalf("progress=%d/%d, want %d/%d", lastDone, lastTotal, len(payload), pin.TotalBytes)
	}
	if s.Status(pin.Model, pin.Device).State != StateReady {
		t.Fatal("model not ready after resumed unknown-length download")
	}
}

func TestDownloadFailsFastOnInconsistentContentRange404AndSHA256(t *testing.T) {
	for _, mode := range []string{"404", "bad-content-range", "oversized", "sha256", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			s, _, signed := bundleFixture(t)
			pin, raw := pinnedBundle(t, signed)
			const payload = "weights"
			var payloadCalls atomic.Int32
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "canceled" {
				cancel()
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch filepath.Base(r.URL.Path) {
				case "manifest.json":
					_, _ = w.Write(raw)
				case signed.Manifest.Artifact.Name:
					call := payloadCalls.Add(1)
					switch mode {
					case "404":
						w.WriteHeader(http.StatusNotFound)
					case "bad-content-range":
						if call == 1 {
							w.Header().Set("Content-Length", "7")
							_, _ = w.Write([]byte(payload[:3]))
							return
						}
						w.Header().Set("Content-Range", "bytes 2-6/7")
						w.WriteHeader(http.StatusPartialContent)
						_, _ = w.Write([]byte(payload[2:]))
					case "oversized":
						// Unknown-length stream sending more bytes than manifest allows.
						flusher, _ := w.(http.Flusher)
						_, _ = w.Write([]byte(payload + "extra"))
						if flusher != nil {
							flusher.Flush()
						}
					case "sha256":
						_, _ = w.Write([]byte(strings.Repeat("x", len(payload))))
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			err := s.download(ctx, modelBucket{base: srv.URL, client: srv.Client(), retry: fastModelStoreRetry()}, pin, nil)
			if err == nil {
				t.Fatalf("mode %s unexpectedly succeeded", mode)
			}
			wantCalls := int32(1)
			switch mode {
			case "bad-content-range":
				wantCalls = 2 // 1 short read + 1 inconsistent Content-Range (fails fast, no 3rd attempt)
			case "canceled":
				wantCalls = 0
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("err=%v, want context.Canceled", err)
				}
			}
			if payloadCalls.Load() != wantCalls {
				t.Fatalf("mode %s payloadCalls=%d, want %d (err=%v)", mode, payloadCalls.Load(), wantCalls, err)
			}
			if s.Status(pin.Model, pin.Device).State == StateReady {
				t.Fatalf("mode %s published unverified model", mode)
			}
			if mode == "sha256" {
				partialPath := filepath.Join(s.Root(), "partials", signed.Manifest.Artifact.Digest)
				if _, statErr := os.Stat(partialPath); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("corrupted partial survived sha256 failure: %v", statErr)
				}
			}
		})
	}
}
