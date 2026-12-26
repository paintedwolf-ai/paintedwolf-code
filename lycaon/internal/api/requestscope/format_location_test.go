package requestscope

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

// SessionProject.LocateFormatError preserves checkout worktree identity from
// the resolved request scope in a linked checkout and leaves it empty in the
// main checkout, even when both checkouts have different overlay files.
func TestSessionProjectLocateFormatErrorPreservesCheckout(t *testing.T) {
	mainDir, linkedDir := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "mkdir main overlay", os.MkdirAll(settingsoverlay.Dir(mainDir), 0o700))
	testutil.FailErr(t, "write main v3", os.WriteFile(settingsoverlay.FormatPath(mainDir), []byte("overlay_format: 3\n"), 0o600))
	testutil.FailErr(t, "mkdir linked overlay", os.MkdirAll(settingsoverlay.Dir(linkedDir), 0o700))
	testutil.FailErr(t, "write linked ignores", os.WriteFile(filepath.Join(settingsoverlay.Dir(linkedDir), settingsoverlay.BasenameIgnores), []byte("version: 1\n"), 0o600))
	testutil.FailErr(t, "write linked v2", os.WriteFile(settingsoverlay.FormatPath(linkedDir), []byte("overlay_format: 2\n"), 0o600))

	err := settingsoverlay.CreateCurrentFormat(linkedDir)
	if err == nil {
		t.Fatal("CreateCurrentFormat on linked v2 unexpectedly succeeded")
	}
	// Linked checkout bytes must stay untouched.
	gotBytes, readErr := os.ReadFile(settingsoverlay.FormatPath(linkedDir))
	testutil.FailErr(t, "read linked overlay.yaml", readErr)
	if string(gotBytes) != "overlay_format: 2\n" {
		t.Fatalf("linked overlay.yaml modified to %q", gotBytes)
	}

	const projID, rootID, wtID = "proj-1", "root-1", "wt-linked"
	linkedScope := SessionProject{
		Project:        &project.Project{ID: projID},
		Roots:          []projectroot.RootRef{{ID: rootID, Path: linkedDir}},
		WorktreeByRoot: map[string]string{rootID: wtID},
	}
	located := linkedScope.LocateFormatError(err)
	var formatErr *settingsoverlay.FormatError
	if !errors.As(located, &formatErr) || formatErr.File == nil {
		t.Fatalf("linked LocateFormatError = %v, want located FormatError", located)
	}
	if formatErr.File.ProjectID != projID || formatErr.File.RootID != rootID || formatErr.File.WorktreeID != wtID {
		t.Fatalf("linked target = %+v, want project=%s root=%s worktree=%s", formatErr.File, projID, rootID, wtID)
	}

	// Main checkout target has empty WorktreeID.
	testutil.FailErr(t, "write main ignores", os.WriteFile(filepath.Join(settingsoverlay.Dir(mainDir), settingsoverlay.BasenameIgnores), []byte("version: 1\n"), 0o600))
	testutil.FailErr(t, "write main v2", os.WriteFile(settingsoverlay.FormatPath(mainDir), []byte("overlay_format: 2\n"), 0o600))
	mainErr := settingsoverlay.CreateCurrentFormat(mainDir)
	mainScope := SessionProject{
		Project: &project.Project{ID: projID},
		Roots:   []projectroot.RootRef{{ID: rootID, Path: mainDir}},
	}
	mainLocated := mainScope.LocateFormatError(mainErr)
	var mainFormatErr *settingsoverlay.FormatError
	if !errors.As(mainLocated, &mainFormatErr) || mainFormatErr.File == nil || mainFormatErr.File.WorktreeID != "" {
		t.Fatalf("main LocateFormatError = %+v, want empty WorktreeID", mainFormatErr)
	}
}
