package bundled

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/testutil"
)

func withFastReleaseRetry(t *testing.T) {
	t.Helper()
	prev := releaseRetryPolicy
	releaseRetryPolicy = func() httpclient.RetryPolicy {
		p := httpclient.DefaultDownloadRetry()
		p.Sleep = func(context.Context, time.Duration) error { return nil }
		return p
	}
	t.Cleanup(func() { releaseRetryPolicy = prev })
}

func TestReleaseClientDefaultsToHTTPClientDownload(t *testing.T) {
	client := releaseClient(nil)
	if client.Transport == nil {
		t.Fatal("default release client has nil transport")
	}
	if client.Timeout != 0 {
		t.Fatalf("default release client Timeout = %v, want 0 (stall-protected download client)", client.Timeout)
	}
	if client.CheckRedirect == nil {
		t.Fatal("default release client missing CheckRedirect")
	}
}

func TestStoreReleaseArchiveRetriesTransientAndFailsFastOnTerminal(t *testing.T) {
	withFastReleaseRetry(t)
	raw := []byte("release-archive-payload-bytes")
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])

	t.Run("recovers from 503, 429, and short read", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch calls.Add(1) {
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 2:
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
			case 3:
				w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
				_, _ = w.Write(raw[:8])
			default:
				_, _ = w.Write(raw)
			}
		}))
		defer srv.Close()

		root := t.TempDir()
		pin := &ReleaseArtifact{URL: srv.URL + "/opengrep.tar.gz", SHA256: digest, Bytes: int64(len(raw))}
		testutil.FailErr(t, "storeReleaseArchive recovery", storeReleaseArchive(t.Context(), root, pin, ReleaseFetchOptions{Client: srv.Client()}))
		if calls.Load() != 4 {
			t.Fatalf("calls = %d, want 4", calls.Load())
		}
		got, err := os.ReadFile(filepath.Join(root, digest+".tar.gz"))
		testutil.FailErr(t, "read stored archive", err)
		if !bytes.Equal(got, raw) {
			t.Fatalf("stored archive mismatch")
		}
	})

	t.Run("fails fast on 404, sha256 mismatch, oversized, and canceled", func(t *testing.T) {
		for _, mode := range []string{"404", "sha256", "oversized", "canceled"} {
			t.Run(mode, func(t *testing.T) {
				var calls atomic.Int32
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if mode == "canceled" {
					cancel()
				}
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					switch mode {
					case "404":
						w.WriteHeader(http.StatusNotFound)
					case "sha256":
						_, _ = w.Write(bytes.Repeat([]byte("x"), len(raw)))
					case "oversized":
						_, _ = w.Write(append(append([]byte(nil), raw...), 1))
					}
				}))
				defer srv.Close()

				root := t.TempDir()
				pin := &ReleaseArtifact{URL: srv.URL + "/opengrep.tar.gz", SHA256: digest, Bytes: int64(len(raw))}
				err := storeReleaseArchive(ctx, root, pin, ReleaseFetchOptions{Client: srv.Client()})
				if err == nil {
					t.Fatalf("mode %s unexpectedly succeeded", mode)
				}
				wantCalls := int32(1)
				if mode == "canceled" {
					wantCalls = 0
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("err=%v, want context.Canceled", err)
					}
				}
				if calls.Load() != wantCalls {
					t.Fatalf("mode %s calls=%d, want %d (err=%v)", mode, calls.Load(), wantCalls, err)
				}
				entries, readErr := os.ReadDir(root)
				testutil.FailErr(t, "read cache root", readErr)
				if len(entries) != 0 {
					t.Fatalf("mode %s left temp/archive files in root: %v", mode, entries)
				}
			})
		}
	})
}

func TestReadAttestedDescriptorRetriesTransientFailures(t *testing.T) {
	withFastReleaseRetry(t)
	const body = `{"version":"1.0.0"}`
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write([]byte(body[:5]))
		default:
			_, _ = w.Write([]byte(body))
		}
	}))
	defer srv.Close()

	got, err := readAttestedDescriptor(t.Context(), AttestedReleaseSelection{
		Descriptor: srv.URL + "/release.json",
		Fetch:      ReleaseFetchOptions{Client: srv.Client()},
	})
	testutil.FailErr(t, "readAttestedDescriptor recovery", err)
	if string(got) != body || calls.Load() != 3 {
		t.Fatalf("got=%q calls=%d, want %q after 3 calls", got, calls.Load(), body)
	}
}
