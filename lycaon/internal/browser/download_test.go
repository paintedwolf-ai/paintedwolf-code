package browser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
)

const testDownloadFrame = proto.PageFrameID("frame-1")

func shortDownloadWaits(t *testing.T) {
	t.Helper()
	settle, finish := downloadSettle, downloadFinish
	downloadSettle, downloadFinish = 10*time.Millisecond, 2*time.Second
	t.Cleanup(func() { downloadSettle, downloadFinish = settle, finish })
}

func admitAny(context.Context, DownloadCandidate) error { return nil }

func newTestDownloads(staging, dir string, admit AdmitDownload) *pageDownloads {
	return &pageDownloads{staging: staging, dir: dir, admit: admit, frame: testDownloadFrame, changed: make(chan struct{}, 1)}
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
	got := d.finish(t.Context(), t.Context())
	want := []DownloadRecord{{URL: "http://x/a.txt", SuggestedFilename: "a.txt", State: DownloadDenied}}
	if !slices.Equal(got, want) {
		t.Fatalf("downloads = %+v, want %+v", got, want)
	}
	if again := d.finish(t.Context(), t.Context()); !slices.Equal(again, got) {
		t.Fatalf("second finish = %+v", again)
	}
	var none *pageDownloads
	if none.finish(t.Context(), t.Context()) != nil {
		t.Fatal("nil downloads reported records")
	}
}

func TestCompletedDownloadPublishesExactBytesWithoutReplacing(t *testing.T) {
	shortDownloadWaits(t)
	dir, staging := t.TempDir(), t.TempDir()
	payload := []byte("attachment bytes\n")
	testutil.FailErr(t, "seed existing", os.WriteFile(filepath.Join(dir, "report.txt"), []byte("keep"), 0o600))
	var reviewed []DownloadCandidate
	d := newTestDownloads(staging, dir, func(_ context.Context, file DownloadCandidate) error {
		if _, err := os.Lstat(file.Path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s was reviewed after it appeared: %v", file.Path, err)
		}
		reviewed = append(reviewed, file)
		return nil
	})
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "g1", SuggestedFilename: "../report.txt"})
	stage(t, staging, "g1", payload)
	stage(t, staging, "other-page", []byte("not this page"))
	d.progress(&proto.BrowserDownloadProgress{GUID: "g1", State: proto.BrowserDownloadProgressStateInProgress})
	d.progress(&proto.BrowserDownloadProgress{GUID: "g1", State: proto.BrowserDownloadProgressStateCompleted})

	got := d.finish(t.Context(), t.Context())
	sum := sha256.Sum256(payload)
	want := filepath.Join(dir, "report (1).txt")
	if len(got) != 1 || got[0].State != DownloadCompleted || got[0].Path != want ||
		got[0].Bytes != int64(len(payload)) || got[0].SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("downloads = %+v", got)
	}
	if len(reviewed) != 1 || reviewed[0].Path != want || string(reviewed[0].Content) != string(payload) ||
		reviewed[0].Bytes != got[0].Bytes || reviewed[0].SHA256 != got[0].SHA256 {
		t.Fatalf("reviewed = %+v, want the free name with its exact bytes once", reviewed)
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
	d := newTestDownloads(staging, dir, admitAny)
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "canceled"})
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "stuck"})
	stage(t, staging, "canceled", []byte("partial"))
	stage(t, staging, "stuck", []byte("partial"))
	stage(t, staging, "other-page", []byte("not this page"))
	d.progress(&proto.BrowserDownloadProgress{GUID: "canceled", State: proto.BrowserDownloadProgressStateCanceled})

	got := d.finish(t.Context(), t.Context())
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
	shortDownloadWaits(t)
	downloadSettle = time.Hour
	d := newTestDownloads(t.TempDir(), t.TempDir(), admitAny)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := d.finish(ctx, t.Context()); len(got) != 0 {
		t.Fatalf("downloads = %+v", got)
	}
}

func TestFailedPublishReportsCanceled(t *testing.T) {
	shortDownloadWaits(t)
	dir := t.TempDir()
	d := newTestDownloads(t.TempDir(), dir, admitAny)
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "missing", SuggestedFilename: "a.txt"})
	d.progress(&proto.BrowserDownloadProgress{GUID: "missing", State: proto.BrowserDownloadProgressStateCompleted})
	got := d.finish(t.Context(), t.Context())
	if len(got) != 1 || got[0].State != DownloadCanceled || got[0].Path != "" {
		t.Fatalf("downloads = %+v", got)
	}
}

func TestRefusedDownloadNeverAppearsAndLeavesOthersIntact(t *testing.T) {
	shortDownloadWaits(t)
	dir, staging := t.TempDir(), t.TempDir()
	refusal := errors.New("refused by review")
	d := newTestDownloads(staging, dir, func(_ context.Context, file DownloadCandidate) error {
		if filepath.Base(file.Path) == "refused.txt" {
			return refusal
		}
		return nil
	})
	for guid, name := range map[string]string{"g1": "refused.txt", "g2": "kept.txt"} {
		d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: guid, SuggestedFilename: name})
		stage(t, staging, guid, []byte(name))
		d.progress(&proto.BrowserDownloadProgress{GUID: guid, State: proto.BrowserDownloadProgressStateCompleted})
	}
	byName := map[string]DownloadRecord{}
	for _, record := range d.finish(t.Context(), t.Context()) {
		byName[record.SuggestedFilename] = record
	}
	if got := byName["refused.txt"]; got.State != DownloadDenied || got.Path != "" || !errors.Is(got.Refusal, refusal) {
		t.Fatalf("refused download = %+v", got)
	}
	if got := byName["kept.txt"]; got.State != DownloadCompleted {
		t.Fatalf("admitted download = %+v", got)
	}
	if names := entries(t, dir); !slices.Equal(names, []string{"kept.txt"}) {
		t.Fatalf("destination entries = %v, want only the admitted file and no staged remains", names)
	}
	if left := entries(t, staging); len(left) != 0 {
		t.Fatalf("staging kept %v", left)
	}
}

// The drive's budget covers browser work; a review belongs to the call.
func TestDownloadReviewOutlivesTheDrive(t *testing.T) {
	shortDownloadWaits(t)
	dir, staging := t.TempDir(), t.TempDir()
	drive, endDrive := context.WithCancel(t.Context())
	endDrive()
	d := newTestDownloads(staging, dir, func(ctx context.Context, _ DownloadCandidate) error { return ctx.Err() })
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "g1", SuggestedFilename: "a.txt"})
	stage(t, staging, "g1", []byte("a"))
	d.progress(&proto.BrowserDownloadProgress{GUID: "g1", State: proto.BrowserDownloadProgressStateCompleted})
	if got := d.finish(drive, t.Context()); len(got) != 1 || got[0].State != DownloadCompleted {
		t.Fatalf("downloads = %+v", got)
	}
}

func TestReviewContentOmitsAFileTooLargeToShow(t *testing.T) {
	content := &reviewContent{}
	chunk := make([]byte, sourceblob.MaxRevisionContentBytes)
	for _, part := range [][]byte{chunk, {1}, {2}} {
		if n, err := content.Write(part); err != nil || n != len(part) {
			t.Fatalf("write = %d, %v", n, err)
		}
	}
	if len(content.bytes) != 0 {
		t.Fatalf("kept %d bytes of an oversized file", len(content.bytes))
	}
}
