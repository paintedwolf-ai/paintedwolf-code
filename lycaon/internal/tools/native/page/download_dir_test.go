package page

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordedMutations struct{ paths []tools.PrimaryMutation }

func (r *recordedMutations) RecordPrimaryMutation(_ context.Context, _, rootID, relPath string) {
	r.paths = append(r.paths, tools.PrimaryMutation{RootID: rootID, RelPath: relPath})
}

func downloadDirContext(root string, recorder tools.PrimaryMutationRecorder) tools.ToolContext {
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "session"},
		Source: tools.InvocationSource{
			Roots:            []projectroot.RootRef{{ID: "project", Label: "app", Path: root, IsPrimary: true}},
			ActiveRootID:     "project",
			MutationRecorder: recorder,
		},
	}
}

func requireDownloadDirReject(t *testing.T, err error, reason string) {
	t.Helper()
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.CaptureDownloadDirDenied || reject.Data["reason"] != reason {
		t.Fatalf("err = %v, want CAPTURE_DOWNLOAD_DIR_DENIED %s", err, reason)
	}
}

func TestCaptureDownloadDirOmittedKeepsDownloadsDenied(t *testing.T) {
	resolved, err := resolveCaptureDownloadDir(t.Context(), downloadDirContext(t.TempDir(), nil), "  ")
	testutil.FailErr(t, "resolve omitted download dir", err)
	if resolved.Abs != "" {
		t.Fatalf("download dir = %q, want none", resolved.Abs)
	}
	if downloadAdmission(tools.ToolContext{}, resolved) != nil {
		t.Fatal("omitted download dir admits files")
	}
}

func TestCaptureDownloadDirAdmitsProjectFolderAndRecordsSavedFiles(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "create downloads", os.Mkdir(filepath.Join(root, "downloads"), 0o750))
	recorder := &recordedMutations{}
	tctx := downloadDirContext(root, recorder)
	resolved, err := resolveCaptureDownloadDir(t.Context(), tctx, "downloads")
	testutil.FailErr(t, "resolve project download dir", err)
	if resolved.Abs != filepath.Join(root, "downloads") {
		t.Fatalf("download dir = %q", resolved.Abs)
	}
	recorder.paths = nil
	var reviewed []tools.FileChange
	refusal := &toolrejection.ToolReject{Code: policycode.ApprovalRuleDenied}
	tctx.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		reviewed = append(reviewed, changes...)
		if filepath.Base(changes[0].Path) == "refused.txt" {
			return refusal
		}
		return nil
	}
	outcomes := downloadAdmission(tctx, resolved)(t.Context(), []browser.DownloadCandidate{
		{Path: filepath.Join(resolved.Abs, "refused.txt")},
		{Path: filepath.Join(resolved.Abs, "report.txt"), Bytes: 4, SHA256: "hash", Content: []byte("text")},
	})
	if len(outcomes) != 2 || !errors.Is(outcomes[0], refusal) || outcomes[1] != nil {
		t.Fatalf("outcomes = %v, want only the first file refused", outcomes)
	}
	got := reviewed[len(reviewed)-1]
	wantPreview := api.ApprovalFileChange{RootID: "project", Path: "downloads/report.txt", Operation: "create", After: "text", AfterSHA256: "hash", AfterBytes: 4}
	if got.Path != filepath.Join(resolved.Abs, "report.txt") || got.Preview != wantPreview {
		t.Fatalf("reviewed = %+v", got)
	}
	want := tools.PrimaryMutation{RootID: "project", RelPath: "downloads/report.txt"}
	if len(recorder.paths) != 1 || recorder.paths[0] != want {
		t.Fatalf("recorded = %+v, want %+v", recorder.paths, want)
	}
}

func TestCaptureDownloadDirRefusesFoldersTheUserDidNotChoose(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "notes.txt"), []byte("x"), 0o600))
	tctx := downloadDirContext(root, nil)

	_, err := resolveCaptureDownloadDir(t.Context(), tctx, t.TempDir())
	requireDownloadDirReject(t, err, "not_writable")
	_, err = resolveCaptureDownloadDir(t.Context(), tctx, "notes.txt")
	requireDownloadDirReject(t, err, "not_a_directory")
	_, err = resolveCaptureDownloadDir(t.Context(), tctx, "missing")
	requireDownloadDirReject(t, err, "not_a_directory")
}

// The caller reads why each file was left out. One that only failed to arrive is
// told by its state.
func TestCaptureStatesWhyEachDownloadWasRefused(t *testing.T) {
	refused := func(err error) browser.DownloadRecord {
		return browser.DownloadRecord{State: browser.DownloadDenied, Path: "/saved/file", Refusal: err}
	}
	for _, tc := range []struct {
		record browser.DownloadRecord
		want   string
	}{
		{browser.DownloadRecord{State: browser.DownloadCompleted}, ""},
		{browser.DownloadRecord{State: browser.DownloadCanceled}, ""},
		{refused(&toolrejection.ToolReject{Code: policycode.ApprovalRuleDenied}), policycode.ApprovalRuleDenied.String()},
		{refused(errors.New("review unavailable")), "review unavailable"},
	} {
		downloads := []browser.DownloadRecord{tc.record}
		if got := capturedDownloads(t.Context(), downloads); got[0].Refusal != tc.want || got[0].Path != tc.record.Path {
			t.Errorf("%+v reported as %+v, want refusal %q", tc.record, got[0], tc.want)
		}
		if hint := refusedDownloadHint(t.Context(), downloads); (hint != "") != (tc.want != "") {
			t.Errorf("%+v has the hint %q", tc.record, hint)
		}
	}
}

// A drive that fails still names the files it left, with or without a recording.
func TestFailedDriveNamesItsDownloads(t *testing.T) {
	failed := &browserengine.RejectError{Code: policycode.CaptureActionFailed, Data: map[string]any{"index": 1}}
	out := browser.CaptureResult{Downloads: []browser.DownloadRecord{{State: browser.DownloadCompleted, Path: "/saved/report.txt"}}}
	reject := toolrejection.AsToolReject(recordedFailure(t.Context(), tools.ToolContext{}, out, failed))
	if reject == nil || reject.Code != failed.Code {
		t.Fatalf("rejection = %v", reject)
	}
	files, _ := reject.Data["downloads"].([]capturedDownload)
	if len(files) != 1 || files[0].Path != "/saved/report.txt" || reject.Data["recorded"] != nil || reject.Data["index"] != 1 {
		t.Fatalf("rejection data = %+v", reject.Data)
	}
}

// Saving that failed after the file had its name still names the file, and says
// that something about it is uncertain. The two causes read differently.
func TestCaptureSaysWhatIsUncertainAboutASavedDownload(t *testing.T) {
	hints := map[string]bool{}
	for _, publication := range []fseffect.PublicationState{fseffect.PublicationReplaced, fseffect.PublicationDurable} {
		for _, verified := range []bool{false, true} {
			saved := browser.DownloadRecord{State: browser.DownloadCompleted, Path: "/saved/report.txt", Publication: publication, Verified: verified}
			got := capturedDownloads(t.Context(), []browser.DownloadRecord{saved})[0]
			if got.State != browser.DownloadCompleted || got.Path != saved.Path || got.Refusal != "" || got.Failure != "" || (got.Hint != "") == verified {
				t.Errorf("publication %d verified %t reported as %+v", publication, verified, got)
			}
			if !verified {
				hints[got.Hint] = true
			}
		}
	}
	partial := browser.DownloadRecord{State: browser.DownloadPending, Path: "/saved/report.txt", Publication: fseffect.PublicationIncomplete, Failure: errors.New("no space left")}
	got := capturedDownloads(t.Context(), []browser.DownloadRecord{partial})[0]
	if got.State != partial.State || got.Path != partial.Path || !strings.Contains(got.Hint, partial.Failure.Error()) {
		t.Errorf("incomplete file reported as %+v", got)
	}
	unheld := browser.DownloadRecord{SuggestedFilename: "report.txt", State: browser.DownloadPending, Failure: errors.New("disk full")}
	gotUnheld := capturedDownloads(t.Context(), []browser.DownloadRecord{unheld})[0]
	if gotUnheld.State != browser.DownloadPending || gotUnheld.SuggestedFilename != "report.txt" || gotUnheld.Path != "" || gotUnheld.Hint != "" || !strings.Contains(gotUnheld.Failure, "disk full") {
		t.Errorf("unheld download reported as %+v", gotUnheld)
	}
	if len(hints) != 2 {
		t.Errorf("the hints do not tell the causes apart: %v", hints)
	}
}
