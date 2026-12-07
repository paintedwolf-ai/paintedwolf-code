package browser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"testing"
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

func newTestDownloads(dir string, record func(string)) *pageDownloads {
	return &pageDownloads{dir: dir, record: record, frame: testDownloadFrame, changed: make(chan struct{}, 1)}
}

func stage(t *testing.T, dir, guid string, data []byte) {
	t.Helper()
	testutil.FailErr(t, "stage download", os.WriteFile(filepath.Join(dir, guid), data, 0o600))
}

func TestDownloadsWithoutDestinationAreDenied(t *testing.T) {
	shortDownloadWaits(t)
	d := newTestDownloads("", nil)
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
	dir := t.TempDir()
	payload := []byte("attachment bytes\n")
	testutil.FailErr(t, "seed existing", os.WriteFile(filepath.Join(dir, "report.txt"), []byte("keep"), 0o600))
	var recorded []string
	d := newTestDownloads(dir, func(path string) { recorded = append(recorded, path) })
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "g1", SuggestedFilename: "../report.txt"})
	stage(t, dir, "g1", payload)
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
	if _, err := os.Stat(filepath.Join(dir, "g1")); !os.IsNotExist(err) {
		t.Fatalf("staged file remains: %v", err)
	}
}

func TestCanceledAndUnfinishedDownloadsLeaveNoStagedFile(t *testing.T) {
	shortDownloadWaits(t)
	downloadFinish = 50 * time.Millisecond
	dir := t.TempDir()
	d := newTestDownloads(dir, nil)
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "canceled"})
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "stuck"})
	stage(t, dir, "canceled", []byte("partial"))
	stage(t, dir, "stuck", []byte("partial"))
	d.progress(&proto.BrowserDownloadProgress{GUID: "canceled", State: proto.BrowserDownloadProgressStateCanceled})

	got := d.finish(t.Context())
	if len(got) != 2 || got[0].State != DownloadCanceled || got[1].State != DownloadPending || got[0].Path != "" || got[1].Path != "" {
		t.Fatalf("downloads = %+v", got)
	}
	if entries := entries(t, dir); len(entries) != 0 {
		t.Fatalf("destination kept %v", entries)
	}
}

func TestDownloadWaitEndsWithContext(t *testing.T) {
	shortDownloadWaits(t)
	downloadSettle = time.Hour
	d := newTestDownloads(t.TempDir(), nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := d.finish(ctx); len(got) != 0 {
		t.Fatalf("downloads = %+v", got)
	}
}

func TestFailedPublishReportsCanceled(t *testing.T) {
	shortDownloadWaits(t)
	dir := t.TempDir()
	d := newTestDownloads(dir, nil)
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "missing", SuggestedFilename: "a.txt"})
	d.progress(&proto.BrowserDownloadProgress{GUID: "missing", State: proto.BrowserDownloadProgressStateCompleted})
	got := d.finish(t.Context())
	if len(got) != 1 || got[0].State != DownloadCanceled || got[0].Path != "" {
		t.Fatalf("downloads = %+v", got)
	}
}
