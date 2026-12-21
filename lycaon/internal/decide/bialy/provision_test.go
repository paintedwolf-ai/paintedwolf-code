package bialy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/testutil"
)

func bialyDownloadFixture() (Model, ModelFile, []byte, httpclient.RetryPolicy) {
	payload := []byte("bialy-checkpoint-weights-0123456789")
	sum := sha256.Sum256(payload)
	model := Model{ID: "org/model", Revision: "rev1"}
	file := ModelFile{
		Path:   "weights.bin",
		Size:   int64(len(payload)),
		SHA256: hex.EncodeToString(sum[:]),
	}
	policy := httpclient.DefaultDownloadRetry()
	policy.Sleep = func(context.Context, time.Duration) error { return nil }
	return model, file, payload, policy
}

func assertNoPartialFiles(t *testing.T, dir string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "*.partial-*"))
	testutil.FailErr(t, "glob partial files", err)
	if len(matches) != 0 {
		t.Fatalf("leaked partial files: %v", matches)
	}
}

func TestFetchFileRecoversFromTransientFailures(t *testing.T) {
	t.Parallel()
	model, file, payload, policy := bialyDownloadFixture()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
		case 3:
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload[:10])
		default:
			_, _ = w.Write(payload)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	target := filepath.Join(dir, file.Path)

	testutil.FailErr(t, "fetchFile recovery", fetchFileWith(t.Context(), srv.Client(), srv.URL, policy, model, file, target, nil))
	if calls.Load() != 4 {
		t.Fatalf("calls = %d, want 4", calls.Load())
	}
	got, err := os.ReadFile(target)
	testutil.FailErr(t, "read fetched file", err)
	if string(got) != string(payload) {
		t.Fatalf("got %q, want %q", got, payload)
	}
	assertNoPartialFiles(t, dir)
}

func TestFetchFileFailsFastOnTerminalErrorsWithoutLeakingTempFiles(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"404", "oversized", "sha256", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			model, file, payload, policy := bialyDownloadFixture()
			var calls atomic.Int32
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "canceled" {
				cancel()
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				switch mode {
				case "404":
					w.WriteHeader(http.StatusNotFound)
				case "oversized":
					_, _ = w.Write(append(append([]byte(nil), payload...), 'x'))
				case "sha256":
					_, _ = w.Write([]byte(strings.Repeat("z", len(payload))))
				}
			}))
			defer srv.Close()

			dir := t.TempDir()
			target := filepath.Join(dir, file.Path)

			err := fetchFileWith(ctx, srv.Client(), srv.URL, policy, model, file, target, nil)
			if err == nil {
				t.Fatalf("mode %s unexpectedly succeeded", mode)
			}
			wantCalls := int32(1)
			if mode == "canceled" {
				wantCalls = 0
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("err = %v, want context.Canceled", err)
				}
			}
			if calls.Load() != wantCalls {
				t.Fatalf("mode %s made %d calls, want %d (err=%v)", mode, calls.Load(), wantCalls, err)
			}
			if _, statErr := os.Stat(target); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("target exists after terminal failure: %v", statErr)
			}
			assertNoPartialFiles(t, dir)
		})
	}
}
