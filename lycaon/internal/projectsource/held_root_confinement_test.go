package projectsource

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

type testProjectSource struct {
	roots []projectroot.RootRef
}

func (t testProjectSource) SourceID() string                     { return "proj-1" }
func (t testProjectSource) BranchForRoot(string) sourcebranch.ID { return sourcebranch.Trunk }
func (t testProjectSource) WorkspaceID() string                  { return "ws-1" }
func (t testProjectSource) SourceRoots() []projectroot.RootRef   { return t.roots }

func TestProjectSourceHeldRootReadWriteAndRecoveryArea(t *testing.T) {
	rootDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	testutil.FailErr(t, "write outside file", os.WriteFile(outsideFile, []byte("secret\n"), 0o600))

	goodFile := filepath.Join(rootDir, "hello.txt")
	testutil.FailErr(t, "write inside file", os.WriteFile(goodFile, []byte("hello\n"), 0o644))
	testutil.FailErr(t, "symlink escape", os.Symlink(outsideFile, filepath.Join(rootDir, "escape.txt")))

	src := testProjectSource{roots: []projectroot.RootRef{{ID: "primary", Path: rootDir}}}

	// Positive read through held root.
	res, err := ReadProjectSource(src, SourceReadRequest{Path: "hello.txt", RootID: "primary"})
	testutil.FailErr(t, "read inside file", err)
	if res.Content != "hello\n" {
		t.Fatalf("Content = %q, want %q", res.Content, "hello\n")
	}

	// Negative read of outside symlink.
	if _, err := ReadProjectSource(src, SourceReadRequest{Path: "escape.txt", RootID: "primary"}); !errors.Is(err, ErrSourcePathDenied) {
		t.Fatalf("ReadProjectSource(escape.txt) err = %v, want ErrSourcePathDenied", err)
	}

	// Positive write through held read root + fseffect.Replace.
	plan, err := planProjectSourceWrite(src, SourceWriteRequest{
		Path:       "hello.txt",
		RootID:     "primary",
		Content:    "updated\n",
		Encoding:   textfile.UTF8,
		BaseSHA256: res.SHA256,
	})
	testutil.FailErr(t, "plan source write", err)
	testutil.FailErr(t, "apply source write", applySourceMutation(t.Context(), &sourceMutationPlan{
		sourceMutationContent: sourceMutationContent{
			BaseSHA256: plan.BaseSHA256,
			AfterSHA:   plan.Result.SHA256,
			Before:     plan.Result.Before,
			After:      plan.Result.After,
		},
		Kind:     "write",
		RootID:   plan.Result.RootID,
		RootPath: plan.RootPath,
		Path:     plan.Result.Path,
		AbsPath:  plan.Result.AbsPath,
		Changed:  plan.Result.Changed,
	}))
	got, err := os.ReadFile(goodFile)
	testutil.FailErr(t, "read updated file", err)
	if string(got) != "updated\n" {
		t.Fatalf("updated file = %q, want %q", string(got), "updated\n")
	}

	// Negative preimage read of symlink outside root.
	if _, err := readSourceWritePreimage(rootDir, "escape.txt", ""); !errors.Is(err, ErrSourcePathDenied) {
		t.Fatalf("readSourceWritePreimage(escape.txt) err = %v, want ErrSourcePathDenied", err)
	}

	// Recovery area creation bound to held root rejects symlinked overlay dir.
	testutil.FailErr(t, "prepareRecoveryArea valid", prepareRecoveryArea(rootDir))
	if _, err := os.Stat(settingsoverlay.RecoveryDir(rootDir)); err != nil {
		t.Fatalf("recovery dir missing: %v", err)
	}

	symlinkRoot := t.TempDir()
	overlayParent := filepath.Dir(settingsoverlay.RecoveryDir(symlinkRoot))
	if overlayParent != symlinkRoot {
		testutil.FailErr(t, "symlink overlay dir", os.Symlink(outsideDir, overlayParent))
		if err := prepareRecoveryArea(symlinkRoot); err == nil {
			t.Fatal("prepareRecoveryArea traversed symlinked overlay directory")
		}
	}
}
