package browser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-rod/rod/lib/proto"

	"github.com/lycaon/lycaon/internal/fseffect"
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

func admitAny(_ context.Context, files []DownloadCandidate) []error { return make([]error, len(files)) }

// finishDownloads ends the drive, then publishes under the call.
func finishDownloads(d *pageDownloads, drive, call context.Context) []DownloadRecord {
	d.wait(drive)
	taken := d.take()
	defer taken.close()
	return taken.publish(call, fseffect.Replace)
}

// completeDownload stages one attachment the page finished.
func completeDownload(t *testing.T, d *pageDownloads, guid, name string, data []byte) {
	t.Helper()
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: guid, SuggestedFilename: name})
	stage(t, d.staging, guid, data)
	d.progress(&proto.BrowserDownloadProgress{GUID: guid, State: proto.BrowserDownloadProgressStateCompleted})
}

func newTestDownloads(staging, dir string, admit AdmitDownloads) *pageDownloads {
	return &pageDownloads{staging: staging, dir: dir, admit: admit, changed: make(chan struct{}, 1)}
}

func stage(t *testing.T, dir, guid string, data []byte) {
	t.Helper()
	testutil.FailErr(t, "stage download", os.WriteFile(filepath.Join(dir, guid), data, 0o600))
}

func TestDownloadsWithoutDestinationAreDenied(t *testing.T) {
	shortDownloadWaits(t)
	d := newTestDownloads("", "", nil)
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "g1", URL: "http://x/a.txt", SuggestedFilename: "a.txt"})
	got := finishDownloads(d, t.Context(), t.Context())
	want := []DownloadRecord{{URL: "http://x/a.txt", SuggestedFilename: "a.txt", State: DownloadDenied}}
	if !slices.Equal(got, want) {
		t.Fatalf("downloads = %+v, want %+v", got, want)
	}
}

func TestCompletedDownloadPublishesExactBytesWithoutReplacing(t *testing.T) {
	shortDownloadWaits(t)
	dir, staging := t.TempDir(), t.TempDir()
	payload := []byte("attachment bytes\n")
	testutil.FailErr(t, "seed existing", os.WriteFile(filepath.Join(dir, "report.txt"), []byte("keep"), 0o600))
	var reviewed []DownloadCandidate
	d := newTestDownloads(staging, dir, func(_ context.Context, files []DownloadCandidate) []error {
		if names := entries(t, dir); !slices.Equal(names, []string{"report.txt"}) {
			t.Errorf("destination holds %v while the review waits", names)
		}
		reviewed = append(reviewed, files...)
		return make([]error, len(files))
	})
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "g1", SuggestedFilename: "../report.txt"})
	stage(t, staging, "g1", payload)
	stage(t, staging, "other-page", []byte("not this page"))
	d.progress(&proto.BrowserDownloadProgress{GUID: "g1", State: proto.BrowserDownloadProgressStateInProgress})
	d.progress(&proto.BrowserDownloadProgress{GUID: "g1", State: proto.BrowserDownloadProgressStateCompleted})

	got := finishDownloads(d, t.Context(), t.Context())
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

	got := finishDownloads(d, t.Context(), t.Context())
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
			d := newTestDownloads(staging, dir, admitAny)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			start := time.Now()
			if got := finishDownloads(d, ctx, t.Context()); len(got) != 0 {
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
			d := newTestDownloads(staging, dir, admitAny)
			start := time.Now()
			if got := finishDownloads(d, t.Context(), t.Context()); len(got) != 0 {
				t.Fatalf("downloads = %+v", got)
			}
			if elapsed := time.Since(start); elapsed != downloadSettle {
				t.Fatalf("live wait took %v, want %v", elapsed, downloadSettle)
			}
		})
	})
}

func TestFailedHoldReportsFailureNotCanceled(t *testing.T) {
	shortDownloadWaits(t)
	dir := t.TempDir()
	d := newTestDownloads(t.TempDir(), dir, admitAny)
	d.begin(&proto.BrowserDownloadWillBegin{FrameID: testDownloadFrame, GUID: "missing", SuggestedFilename: "a.txt"})
	d.progress(&proto.BrowserDownloadProgress{GUID: "missing", State: proto.BrowserDownloadProgressStateCompleted})
	got := finishDownloads(d, t.Context(), t.Context())
	if len(got) != 1 || got[0].State != DownloadPending || got[0].Path != "" || got[0].Failure == nil || !strings.Contains(got[0].Failure.Error(), "a.txt") {
		t.Fatalf("downloads = %+v", got)
	}
}

func TestRefusedDownloadNeverAppearsAndLeavesOthersIntact(t *testing.T) {
	shortDownloadWaits(t)
	dir := t.TempDir()
	refusal := errors.New("refused by review")
	d := newTestDownloads(t.TempDir(), dir, func(_ context.Context, files []DownloadCandidate) []error {
		outcomes := make([]error, len(files))
		for i, file := range files {
			if filepath.Base(file.Path) == "refused.txt" {
				outcomes[i] = refusal
			}
		}
		return outcomes
	})
	completeDownload(t, d, "g1", "refused.txt", []byte("refused"))
	completeDownload(t, d, "g2", "kept.txt", []byte("kept"))
	got := finishDownloads(d, t.Context(), t.Context())
	if got[0].State != DownloadDenied || got[0].Path != filepath.Join(dir, "refused.txt") || !errors.Is(got[0].Refusal, refusal) {
		t.Fatalf("refused download = %+v", got[0])
	}
	if got[1].State != DownloadCompleted {
		t.Fatalf("admitted download = %+v", got[1])
	}
	if names := entries(t, dir); !slices.Equal(names, []string{"kept.txt"}) {
		t.Fatalf("destination entries = %v, want only the admitted file", names)
	}
}

// All attachments of a call are reviewed in one request, at distinct names, and
// share the content one request can show.
func TestDownloadsAreReviewedTogether(t *testing.T) {
	shortDownloadWaits(t)
	dir := t.TempDir()
	var requests [][]DownloadCandidate
	d := newTestDownloads(t.TempDir(), dir, func(_ context.Context, files []DownloadCandidate) []error {
		requests = append(requests, files)
		return make([]error, len(files))
	})
	large := make([]byte, sourceblob.MaxRevisionContentBytes-1)
	completeDownload(t, d, "g1", "a.txt", []byte("1"))
	completeDownload(t, d, "g2", "large.bin", large)
	completeDownload(t, d, "g3", "A.txt", []byte("3"))
	got := finishDownloads(d, t.Context(), t.Context())
	if len(requests) != 1 || len(requests[0]) != len(got) {
		t.Fatalf("requests = %d, want one that names all %d files", len(requests), len(got))
	}
	paths, shown := map[string]bool{}, 0
	for i, file := range requests[0] {
		paths[strings.ToLower(file.Path)] = true
		shown += len(file.Content)
		if got[i].State != DownloadCompleted || got[i].Path != file.Path || got[i].SHA256 != file.SHA256 {
			t.Errorf("saved %+v, reviewed %s", got[i], file.Path)
		}
	}
	if len(paths) != len(got) {
		t.Errorf("reviewed paths = %v, want one for each file", paths)
	}
	if shown > sourceblob.MaxRevisionContentBytes || requests[0][1].Bytes != int64(len(large)) {
		t.Errorf("the request shows %d bytes", shown)
	}
	if string(requests[0][0].Content) != "1" || len(requests[0][2].Content) != 0 {
		t.Error("content is shown in order while there is room")
	}
}

// What a person approved is a path in a folder. When another program changes
// either during the review, nothing lands anywhere else unreviewed.
func TestDownloadFollowsItsReview(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, dir string)
		state  string
		saved  string
		names  []string
	}{
		"name taken": {
			change: func(t *testing.T, dir string) {
				testutil.FailErr(t, "take the name", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("other"), 0o600))
			},
			state: DownloadCompleted, saved: "a (1).txt", names: []string{"a (1).txt", "a.txt"},
		},
		"folder replaced": {
			change: func(t *testing.T, dir string) {
				testutil.FailErr(t, "move the folder", os.Rename(dir, dir+"-moved"))
				testutil.FailErr(t, "put another in its place", os.Mkdir(dir, 0o750))
			},
			state: DownloadPending,
		},
	} {
		t.Run(name, func(t *testing.T) {
			shortDownloadWaits(t)
			dir := filepath.Join(t.TempDir(), "saved")
			testutil.FailErr(t, "create destination", os.Mkdir(dir, 0o750))
			var reviewed []string
			d := newTestDownloads(t.TempDir(), dir, func(_ context.Context, files []DownloadCandidate) []error {
				if len(reviewed) == 0 {
					tc.change(t, dir)
				}
				for _, file := range files {
					reviewed = append(reviewed, filepath.Base(file.Path))
				}
				return make([]error, len(files))
			})
			completeDownload(t, d, "g1", "a.txt", []byte("bytes"))
			got := finishDownloads(d, t.Context(), t.Context())
			if len(got) != 1 || got[0].State != tc.state {
				t.Fatalf("downloads = %+v, want %s", got, tc.state)
			}
			if tc.state == DownloadPending && (got[0].Failure == nil || got[0].Path != "") {
				t.Fatalf("failed save = %+v", got[0])
			}
			if tc.saved != "" && (filepath.Base(got[0].Path) != tc.saved || reviewed[len(reviewed)-1] != tc.saved) {
				t.Fatalf("saved %s after reviews of %v", got[0].Path, reviewed)
			}
			if names := entries(t, dir); !slices.Equal(names, tc.names) {
				t.Fatalf("destination entries = %v, want %v", names, tc.names)
			}
		})
	}
}

// The drive's budget covers browser work; a review belongs to the call.
func TestDownloadReviewOutlivesTheDrive(t *testing.T) {
	shortDownloadWaits(t)
	drive, endDrive := context.WithCancel(t.Context())
	call, stop := context.WithCancel(t.Context())
	defer stop()
	endDrive()
	dir := t.TempDir()
	d := newTestDownloads(t.TempDir(), dir, admitAny)
	completeDownload(t, d, "g1", "a.txt", []byte("a"))
	if got := finishDownloads(d, drive, call); len(got) != 1 || got[0].State != DownloadCompleted {
		t.Fatalf("downloads = %+v", got)
	}
	d = newTestDownloads(t.TempDir(), dir, func(_ context.Context, files []DownloadCandidate) []error {
		stop()
		return make([]error, len(files))
	})
	completeDownload(t, d, "g1", "stopped.txt", []byte("a"))
	if got := finishDownloads(d, t.Context(), call); len(got) != 1 || got[0].State != DownloadCanceled || len(entries(t, dir)) != 1 {
		t.Fatalf("a stopped call saved %+v", got)
	}
}

// A name can be taken after the last look at it. The file saved there stays, and
// the download is reviewed again at its next name.
func TestDownloadNeverReplacesAFileSavedAtTheLastMoment(t *testing.T) {
	shortDownloadWaits(t)
	dir := t.TempDir()
	taken := filepath.Join(dir, "a.txt")
	replace := func(req fseffect.ReplaceRequest) (fseffect.Result, error) {
		check := req.BeforeCommit
		req.BeforeCommit = func(target fseffect.Target, staged fseffect.Result) error {
			err := check(target, staged)
			if req.Rel == filepath.Base(taken) {
				testutil.FailErr(t, "save another file", os.WriteFile(taken, []byte("other"), 0o600))
			}
			return err
		}
		return fseffect.Replace(req)
	}
	var reviewed []string
	d := newTestDownloads(t.TempDir(), dir, func(_ context.Context, files []DownloadCandidate) []error {
		for _, file := range files {
			reviewed = append(reviewed, filepath.Base(file.Path))
		}
		return make([]error, len(files))
	})
	completeDownload(t, d, "g1", "a.txt", []byte("bytes"))
	attachments := d.take()
	defer attachments.close()
	got := attachments.publish(t.Context(), replace)
	if other, err := os.ReadFile(taken); err != nil || string(other) != "other" {
		t.Errorf("the other program's file = %q, %v", other, err)
	}
	if len(got) != 1 || got[0].State != DownloadCompleted || filepath.Base(got[0].Path) != "a (1).txt" ||
		!slices.Equal(reviewed, []string{"a.txt", "a (1).txt"}) {
		t.Fatalf("downloads = %+v after reviews of %v", got, reviewed)
	}
	if saved, err := os.ReadFile(got[0].Path); err != nil || string(saved) != "bytes" {
		t.Fatalf("saved download = %q, %v", saved, err)
	}
}

// Whatever stands at the destination is reported with its path, whatever failed.
func TestDownloadReportsAFileThatIsInPlace(t *testing.T) {
	for _, tc := range []struct {
		state    fseffect.PublicationState
		verified bool
	}{
		{fseffect.PublicationNotCommitted, false},
		{fseffect.PublicationReplaced, false},
		{fseffect.PublicationReplaced, true},
		{fseffect.PublicationDurable, false},
		{fseffect.PublicationDurable, true},
		{fseffect.PublicationIncomplete, false},
	} {
		reached := tc.state
		shortDownloadWaits(t)
		dir := t.TempDir()
		replace := func(req fseffect.ReplaceRequest) (fseffect.Result, error) {
			if reached == fseffect.PublicationNotCommitted {
				return fseffect.Result{}, os.ErrPermission
			}
			result, err := fseffect.Replace(req)
			testutil.FailErr(t, "publish download", err)
			result.Publication, result.Verified = reached, tc.verified
			if !tc.verified {
				err = os.ErrPermission
			}
			return result, err
		}
		d := newTestDownloads(t.TempDir(), dir, admitAny)
		completeDownload(t, d, "g1", "a.txt", []byte("bytes"))
		taken := d.take()
		t.Cleanup(taken.close)
		got := taken.publish(t.Context(), replace)
		want := DownloadRecord{SuggestedFilename: "a.txt", State: DownloadPending}
		if reached.Committed() {
			sum := sha256.Sum256([]byte("bytes"))
			want.State, want.Path, want.Bytes, want.SHA256 = DownloadCompleted, filepath.Join(dir, "a.txt"), 5, hex.EncodeToString(sum[:])
		}
		if reached == fseffect.PublicationIncomplete {
			want.State, want.Path = DownloadPending, filepath.Join(dir, "a.txt")
		}
		if !reached.Committed() {
			want.Failure = os.ErrPermission
		}
		if len(got) != 1 || got[0].Publication != reached || got[0].Verified != tc.verified || !errors.Is(got[0].Failure, want.Failure) {
			t.Fatalf("downloads = %+v", got)
		}
		if saved := entries(t, dir); (len(saved) != 0) != (reached != fseffect.PublicationNotCommitted) {
			t.Fatalf("destination holds %v", saved)
		}
		if got[0].State != want.State || got[0].Path != want.Path || got[0].Bytes != want.Bytes || got[0].SHA256 != want.SHA256 {
			t.Errorf("publication %d reported as %+v, want %+v", reached, got[0], want)
		}
	}
}

func TestTakenDownloadsStoreInHostDirAndNameDropped(t *testing.T) {
	staging := t.TempDir()
	dir := t.TempDir()
	d := newTestDownloads(staging, dir, admitAny)
	completeDownload(t, d, "g1", "report.pdf", []byte("pdf-bytes"))
	completeDownload(t, d, "g2", "data.csv", []byte("csv-bytes"))

	taken := d.take()
	holdDir := taken.holdDir
	if holdDir == "" {
		t.Fatal("expected host holdDir for completed downloads")
	}
	if _, err := os.Stat(holdDir); err != nil {
		t.Fatalf("holdDir missing before close: %v", err)
	}
	names := taken.completedNames()
	if len(names) != 2 || names[0] != "report.pdf" || names[1] != "data.csv" {
		t.Fatalf("completedNames() = %v, want [report.pdf data.csv]", names)
	}
	// Staged files are already removed while held copies rest in holdDir.
	if _, err := os.Stat(filepath.Join(staging, "g1")); !os.IsNotExist(err) {
		t.Fatalf("staged file g1 still present: %v", err)
	}
	// A non-reject capture error drops finished downloads and names them in the error.
	var out CaptureResult
	baseErr := errors.New("capture timed out")
	gotErr := settleCaptureDownloads(t.Context(), &out, taken, baseErr)
	if !errors.Is(gotErr, baseErr) || !strings.Contains(gotErr.Error(), "report.pdf") || !strings.Contains(gotErr.Error(), "data.csv") {
		t.Fatalf("settleCaptureDownloads err = %v, want baseErr naming report.pdf and data.csv", gotErr)
	}
	if len(out.Downloads) != 0 || len(entries(t, dir)) != 0 {
		t.Fatalf("non-reject error saved downloads: out=%+v dir=%v", out.Downloads, entries(t, dir))
	}
	taken.close()
	if _, err := os.Stat(holdDir); !os.IsNotExist(err) {
		t.Fatalf("holdDir survived close(): %v", err)
	}
}

func TestHeldDownloadsClearedOnRestartAndReportHoldFailure(t *testing.T) {
	cacheDir := t.TempDir()
	pool := NewPool(cacheDir)
	profiles, owned := profileParent(cacheDir)
	if !owned {
		t.Fatalf("profileParent(%q) owned = false, want true", cacheDir)
	}
	profileDir := filepath.Join(profiles, "profile-prev")
	staging := filepath.Join(profileDir, "downloads")
	testutil.FailErr(t, "mkdir staging", os.MkdirAll(staging, 0o700))

	d := newTestDownloads(staging, t.TempDir(), admitAny)
	d.holdRoot = pool.holdRoot
	completeDownload(t, d, "g1", "report.pdf", []byte("pdf"))
	taken := d.take()
	holdDir := taken.holdDir
	if !strings.HasPrefix(holdDir, pool.holdRoot) {
		t.Fatalf("holdDir = %q, want under %q", holdDir, pool.holdRoot)
	}
	// Simulate process ending while a person decides (without calling taken.close()):
	// starting a new Pool clears the leftover held-downloads folder.
	_ = NewPool(cacheDir)
	if _, err := os.Stat(holdDir); !os.IsNotExist(err) {
		t.Fatalf("leftover holdDir survived NewPool restart: %v", err)
	}

	// Fallback temp dir is not host-owned, so NewPool("") must not wipe other holds there.
	tempHold := filepath.Join(os.TempDir(), heldDownloadsDirName, "hold-foreign-"+t.Name())
	testutil.FailErr(t, "mkdir foreign temp hold", os.MkdirAll(tempHold, 0o700))
	t.Cleanup(func() { _ = os.RemoveAll(tempHold) })
	_ = NewPool("")
	if _, err := os.Stat(tempHold); err != nil {
		t.Fatalf("fallback NewPool cleared foreign temp hold %q: %v", tempHold, err)
	}

	// If holding fails (e.g., held-downloads path is blocked by a file), the record
	// reports incomplete with the file name and reason, not canceled.
	blockedCache := t.TempDir()
	blockedPool := NewPool(blockedCache)
	blockedProfiles, _ := profileParent(blockedCache)
	blockedStaging := filepath.Join(blockedProfiles, "profile-blocked", "downloads")
	testutil.FailErr(t, "mkdir blocked staging", os.MkdirAll(blockedStaging, 0o700))
	testutil.FailErr(t, "block held-downloads", os.WriteFile(blockedPool.holdRoot, []byte("not-a-dir"), 0o600))

	dFail := newTestDownloads(blockedStaging, t.TempDir(), admitAny)
	dFail.holdRoot = blockedPool.holdRoot
	completeDownload(t, dFail, "g2", "budget.xlsx", []byte("xlsx"))
	failedTaken := dFail.take()
	defer failedTaken.close()
	if len(failedTaken.records) != 1 {
		t.Fatalf("records = %+v, want 1", failedTaken.records)
	}
	rec := failedTaken.records[0]
	if rec.State != DownloadPending {
		t.Fatalf("hold failure state = %q, want %q (not canceled)", rec.State, DownloadPending)
	}
	if rec.Failure == nil || !strings.Contains(rec.Failure.Error(), "budget.xlsx") {
		t.Fatalf("hold failure error = %v, want error naming budget.xlsx", rec.Failure)
	}
}
