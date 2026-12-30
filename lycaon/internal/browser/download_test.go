package browser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-rod/rod/lib/proto"
	"github.com/lycaon/lycaon/internal/testutil"
)

const testDownloadFrame = proto.PageFrameID("frame-1")

func shortDownloadWaits(t *testing.T) {
	t.Helper()
	settle, finish := downloadSettle, downloadFinish
	downloadSettle, downloadFinish = 10*time.Millisecond, 2*time.Second
	t.Cleanup(func() { downloadSettle, downloadFinish = settle, finish })
}

func newTestDownloads(staging, dir string, record func(string)) *pageDownloads {
	return &pageDownloads{staging: staging, dir: dir, record: record, frame: testDownloadFrame, changed: make(chan struct{}, 1)}
}

func stage(t *testing.T, dir, guid string, data []byte) {
	t.Helper()
	testutil.FailErr(t, "stage download", os.WriteFile(filepath.Join(dir, guid), data, 0o600))
}

func TestDownloadsWithoutDestinationAreDenied(t *testing.T) {
	shortDownloadWaits(t)
	d := newTestDownloads("", "", nil)
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: "other-frame", GUID: "ignored"})
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "g1", URL: "http://x/a.txt", SuggestedFilename: "a.txt"})
	got := d.finish(t.Context())
	want := []DownloadRecord{{URL: "http://x/a.txt", SuggestedFilename: "a.txt", State: DownloadDenied}}
	if !slices.Equal(got, want) {
		t.Fatalf("downloads = %+v, want %+v", got, want)
	}
	if again := d.finish(t.Context()); !slices.Equal(again, got) {
		t.Fatalf("second finish = %+v", again)
	}
	var none *pageDownloads
	if none.finish(t.Context()) != nil {
		t.Fatal("nil downloads reported records")
	}
}

func TestCompletedDownloadPublishesExactBytesWithoutReplacing(t *testing.T) {
	shortDownloadWaits(t)
	dir, staging := t.TempDir(), t.TempDir()
	payload := []byte("attachment bytes\n")
	testutil.FailErr(t, "seed existing", os.WriteFile(filepath.Join(dir, "report.txt"), []byte("keep"), 0o600))
	var recorded []string
	d := newTestDownloads(staging, dir, func(path string) { recorded = append(recorded, path) })
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "g1", SuggestedFilename: "../report.txt"})
	stage(t, staging, "g1", payload)
	stage(t, staging, "other-page", []byte("not this page"))
	d.progress(&proto.BrowserDownloadProgress{GUID: "g1", State: proto.BrowserDownloadProgressStateInProgress})
	d.progress(&proto.BrowserDownloadProgress{GUID: "g1", State: proto.BrowserDownloadProgressStateCompleted})

	got := d.finish(t.Context())
	sum := sha256.Sum256(payload)
	want := filepath.Join(dir, "report (1).txt")
	if len(got) != 1 || got[0].State != DownloadCompleted || got[0].Path != want ||
		got[0].Bytes != int64(len(payload)) || got[0].SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("downloads = %+v", got)
	}
	if !slices.Equal(recorded, []string{filepath.Join(dir, "report.txt"), want}) {
		t.Fatalf("recorded = %v", recorded)
	}
	if kept, _ := os.ReadFile(filepath.Join(dir, "report.txt")); string(kept) != "keep" {
		t.Fatalf("existing file replaced: %q", kept)
	}
	if got, _ := os.ReadFile(want); string(got) != string(payload) {
		t.Fatalf("published bytes = %q", got)
	}
	if names := entries(t, dir); len(names) != 2 {
		t.Fatalf("destination entries = %v", names)
	}
	if left := entries(t, staging); !slices.Equal(left, []string{"other-page"}) {
		t.Fatalf("staging kept %v, want only another page's download", left)
	}
}

func TestCanceledAndUnfinishedDownloadsLeaveNoStagedFile(t *testing.T) {
	shortDownloadWaits(t)
	downloadFinish = 50 * time.Millisecond
	dir, staging := t.TempDir(), t.TempDir()
	d := newTestDownloads(staging, dir, nil)
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "canceled"})
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "stuck"})
	stage(t, staging, "canceled", []byte("partial"))
	stage(t, staging, "stuck", []byte("partial"))
	stage(t, staging, "other-page", []byte("not this page"))
	d.progress(&proto.BrowserDownloadProgress{GUID: "canceled", State: proto.BrowserDownloadProgressStateCanceled})

	got := d.finish(t.Context())
	if len(got) != 2 || got[0].State != DownloadCanceled || got[1].State != DownloadPending || got[0].Path != "" || got[1].Path != "" {
		t.Fatalf("downloads = %+v", got)
	}
	if entries := entries(t, dir); len(entries) != 0 {
		t.Fatalf("destination kept %v", entries)
	}
	if left := entries(t, staging); !slices.Equal(left, []string{"other-page"}) {
		t.Fatalf("staging kept %v, want only another page's download", left)
	}
}

func TestDownloadWaitEndsWithContext(t *testing.T) {
	t.Run("canceled exits before finish timeout", func(t *testing.T) {
		shortDownloadWaits(t)
		downloadSettle, downloadFinish = time.Hour, time.Hour
		staging, dir := t.TempDir(), t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			d := newTestDownloads(staging, dir, nil)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			start := time.Now()
			if got := d.finish(ctx); len(got) != 0 {
				t.Fatalf("downloads = %+v", got)
			}
			if elapsed := time.Since(start); elapsed != 0 {
				t.Fatalf("canceled wait took %v, want 0 (exited via timeout instead of ctx.Done)", elapsed)
			}
		})
	})

	t.Run("live context waits for settle", func(t *testing.T) {
		shortDownloadWaits(t)
		downloadSettle, downloadFinish = 10*time.Millisecond, time.Hour
		staging, dir := t.TempDir(), t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			d := newTestDownloads(staging, dir, nil)
			start := time.Now()
			if got := d.finish(t.Context()); len(got) != 0 {
				t.Fatalf("downloads = %+v", got)
			}
			if elapsed := time.Since(start); elapsed != downloadSettle {
				t.Fatalf("live wait took %v, want %v", elapsed, downloadSettle)
			}
		})
	})
}

func TestFailedPublishReportsCanceled(t *testing.T) {
	shortDownloadWaits(t)
	dir := t.TempDir()
	d := newTestDownloads(t.TempDir(), dir, nil)
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "missing", SuggestedFilename: "a.txt"})
	d.progress(&proto.BrowserDownloadProgress{GUID: "missing", State: proto.BrowserDownloadProgressStateCompleted})
	got := d.finish(t.Context())
	if len(got) != 1 || got[0].State != DownloadCanceled || got[0].Path != "" {
		t.Fatalf("downloads = %+v", got)
	}
}
