package page

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/policycode"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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
	if downloadRecorder(t.Context(), tools.ToolContext{}, resolved) != nil {
		t.Fatal("omitted download dir has a recorder")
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
	downloadRecorder(t.Context(), tctx, resolved)(filepath.Join(resolved.Abs, "report.pdf"))
	want := tools.PrimaryMutation{RootID: "project", RelPath: "downloads/report.pdf"}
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
