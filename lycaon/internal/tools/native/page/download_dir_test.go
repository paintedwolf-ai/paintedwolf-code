package page

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/browser"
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
	admit := downloadAdmission(tctx, resolved)
	if err := admit(t.Context(), browser.DownloadCandidate{Path: filepath.Join(resolved.Abs, "refused.txt")}); !errors.Is(err, refusal) {
		t.Fatalf("refused file err = %v", err)
	}
	if len(recorder.paths) != 0 {
		t.Fatalf("recorded a refused file: %+v", recorder.paths)
	}
	testutil.FailErr(t, "admit report", admit(t.Context(), browser.DownloadCandidate{
		Path: filepath.Join(resolved.Abs, "report.txt"), Bytes: 4, SHA256: "hash", Content: []byte("text"),
	}))
	got := reviewed[len(reviewed)-1]
	wantPreview := api.ApprovalFileChange{RootID: "project", Path: "downloads/report.txt", Operation: "create", After: "text", AfterSHA256: "hash", AfterBytes: 4}
	if got.Path != filepath.Join(resolved.Abs, "report.txt") || got.Folder != resolved.Abs || got.Preview != wantPreview {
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

// A capture reports the first file a person or rule refused. One that only failed
// to arrive is told by its state.
func TestCaptureReportsTheFirstRefusedDownload(t *testing.T) {
	saved := browser.DownloadRecord{State: browser.DownloadCompleted}
	lost := browser.DownloadRecord{State: browser.DownloadCanceled}
	first := browser.DownloadRecord{State: browser.DownloadDenied, Refusal: &toolrejection.ToolReject{Code: policycode.ApprovalRuleDenied}}
	second := browser.DownloadRecord{State: browser.DownloadDenied, Refusal: &toolrejection.ToolReject{Code: policycode.ApprovalDenied}}
	for _, tc := range []struct {
		downloads []browser.DownloadRecord
		want      error
	}{
		{nil, nil},
		{[]browser.DownloadRecord{saved, lost}, nil},
		{[]browser.DownloadRecord{saved, lost, first, second}, first.Refusal},
	} {
		if got := refusedDownload(tc.downloads); !errors.Is(got, tc.want) {
			t.Errorf("refusal of %+v = %v, want %v", tc.downloads, got, tc.want)
		}
	}
}
