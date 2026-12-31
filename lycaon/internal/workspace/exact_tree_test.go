package workspace

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCopyTreeExactPreservesManifest(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	source := filepath.Join(parent, "source")
	destination := filepath.Join(parent, "destination")
	testutil.FailErr(t, "create source", os.Mkdir(source, 0o750))
	nested := filepath.Join(source, "nested")
	testutil.FailErr(t, "create nested directory", os.Mkdir(nested, 0o710))
	filePath := filepath.Join(nested, "draft.txt")
	testutil.FailErr(t, "write source file", os.WriteFile(filePath, []byte("draft bytes"), 0o640))
	testutil.FailErr(t, "create source symlink", os.Symlink("draft.txt", filepath.Join(nested, "current")))

	wantHash, err := TreeSHA256(ctx, source)
	testutil.FailErr(t, "hash source", err)
	plan, rootMode, _, err := PlanTreeExact(ctx, source)
	testutil.FailErr(t, "plan exact tree", err)
	testutil.FailErr(t, "copy exact tree", CopyTreeExact(ctx, source, destination, plan, rootMode, nil))
	gotHash, err := TreeSHA256(ctx, destination)
	testutil.FailErr(t, "hash destination", err)
	if gotHash != wantHash {
		t.Fatalf("destination hash = %q want %q", gotHash, wantHash)
	}
	link, err := os.Readlink(filepath.Join(destination, "nested", "current"))
	testutil.FailErr(t, "read copied symlink", err)
	if link != "draft.txt" {
		t.Fatalf("copied symlink = %q want draft.txt", link)
	}
	info, err := os.Stat(filepath.Join(destination, "nested", "draft.txt"))
	testutil.FailErr(t, "stat copied file", err)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("copied mode = %o want 640", info.Mode().Perm())
	}
}

func TestTreeSHA256ChangesWithFileContent(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "draft.txt")
	testutil.FailErr(t, "write first content", os.WriteFile(path, []byte("first"), 0o600))
	first, err := TreeSHA256(ctx, root)
	testutil.FailErr(t, "hash first content", err)
	testutil.FailErr(t, "write second content", os.WriteFile(path, []byte("second"), 0o600))
	second, err := TreeSHA256(ctx, root)
	testutil.FailErr(t, "hash second content", err)
	if first == second {
		t.Fatal("tree hash did not change with file content")
	}
}

func TestFlushTreeReachesEveryEntryAndLeavesItAsItIs(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, ".git", "objects")
	testutil.FailErr(t, "create folders", os.MkdirAll(nested, 0o700))
	object := filepath.Join(nested, "read-only")
	testutil.FailErr(t, "write object", os.WriteFile(object, []byte("object"), 0o400))
	testutil.FailErr(t, "create dangling link", os.Symlink("nowhere", filepath.Join(root, "link")))
	before, err := TreeSHA256(t.Context(), root)
	testutil.FailErr(t, "hash before", err)
	testutil.FailErr(t, "flush tree", FlushTree(t.Context(), root))
	after, err := TreeSHA256(t.Context(), root)
	testutil.FailErr(t, "hash after", err)
	if before != after {
		t.Fatal("the flush changed the tree")
	}
	if os.Getuid() == 0 {
		return
	}
	testutil.FailErr(t, "make one entry unreadable", os.Chmod(object, 0))
	if err := FlushTree(t.Context(), root); err == nil {
		t.Fatal("an entry that could not be flushed went unsaid")
	}
}

func TestFlushTreeStopsAtTheEntryTheDriveRefused(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	testutil.FailErr(t, "open tree", err)
	defer func() { _ = root.Close() }()
	testutil.FailErr(t, "create folders", root.MkdirAll(filepath.Join("outer", "inner"), 0o700))
	testutil.FailErr(t, "write file", root.WriteFile(filepath.Join("outer", "inner", "file"), []byte("x"), 0o600))
	order := []string{filepath.Join("outer", "inner", "file"), filepath.Join("outer", "inner"), "outer", "."}
	errDrive := errors.New("drive refused")
	for refused := range len(order) + 1 {
		var flushed []string
		flush := func(_ *os.Root, rel string) error {
			flushed = append(flushed, rel)
			if refused < len(order) && rel == order[refused] {
				return errDrive
			}
			return nil
		}
		err := flushTree(t.Context(), root, flush, flush)
		if want := order[:min(refused+1, len(order))]; !slices.Equal(flushed, want) {
			t.Errorf("flushed %q, want %q", flushed, want)
		}
		if refused == len(order) {
			testutil.FailErr(t, "flush without a refusal", err)
		} else if !errors.Is(err, errDrive) {
			t.Errorf("refused flush of %q went unsaid: %v", order[refused], err)
		}
	}
}

func TestCopyTreeExactErrorPreservesFilesPlacedInDestination(t *testing.T) {
	parent := t.TempDir()
	source := filepath.Join(parent, "source")
	destination := filepath.Join(parent, "destination")
	testutil.FailErr(t, "create source", os.Mkdir(source, 0o700))
	testutil.FailErr(t, "write large file", os.WriteFile(filepath.Join(source, "large.bin"), bytes.Repeat([]byte("x"), 64*1024), 0o600))

	errStop := errors.New("stop mid-copy")
	theirs := filepath.Join(destination, "theirs.txt")
	plan, rootMode, _, err := PlanTreeExact(t.Context(), source)
	testutil.FailErr(t, "plan exact tree", err)
	err = CopyTreeExact(t.Context(), source, destination, plan, rootMode, &CopyTreeRecorder{
		AfterChunk: func(_ string, _ int64) error {
			if writeErr := os.WriteFile(theirs, []byte("keep"), 0o600); writeErr != nil {
				return writeErr
			}
			return errStop
		},
	})
	if !errors.Is(err, errStop) {
		t.Fatalf("copy error = %v want errStop", err)
	}
	if got, readErr := os.ReadFile(theirs); readErr != nil || string(got) != "keep" {
		t.Fatalf("file placed in destination during failed copy = %q err=%v", got, readErr)
	}
}

func TestCopyTreeExactEmptyPlanDoesNotRewalkSource(t *testing.T) {
	parent := t.TempDir()
	source := filepath.Join(parent, "source")
	destination := filepath.Join(parent, "destination")
	testutil.FailErr(t, "create source", os.Mkdir(source, 0o700))
	plan, rootMode, _, err := PlanTreeExact(t.Context(), source)
	testutil.FailErr(t, "plan empty source", err)
	testutil.FailErr(t, "write late file", os.WriteFile(filepath.Join(source, "late.txt"), []byte("unplanned"), 0o600))

	testutil.FailErr(t, "copy empty plan", CopyTreeExact(t.Context(), source, destination, plan, rootMode, nil))
	if _, statErr := os.Lstat(filepath.Join(destination, "late.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unplanned file was copied for empty plan: %v", statErr)
	}
}

func TestCopyTreeExactTempRenameNeverReplacesExistingFile(t *testing.T) {
	parent := t.TempDir()
	source := filepath.Join(parent, "source")
	destination := filepath.Join(parent, "destination")
	testutil.FailErr(t, "create source", os.Mkdir(source, 0o700))
	testutil.FailErr(t, "write source file", os.WriteFile(filepath.Join(source, "idea.txt"), []byte("from draft"), 0o600))
	plan, rootMode, _, err := PlanTreeExact(t.Context(), source)
	testutil.FailErr(t, "plan source", err)

	occupant := filepath.Join(destination, "idea.txt")
	err = CopyTreeExact(t.Context(), source, destination, plan, rootMode, &CopyTreeRecorder{
		TempName: ".paintedwolf-stage-tmp-test",
		AfterChunk: func(rel string, _ int64) error {
			if rel == "idea.txt" {
				return os.WriteFile(occupant, []byte("keep person file"), 0o600)
			}
			return nil
		},
	})
	if err == nil {
		t.Fatal("CopyTreeExact overwrote an existing file at the planned name")
	}
	got, readErr := os.ReadFile(occupant)
	testutil.FailErr(t, "read preserved occupant", readErr)
	if string(got) != "keep person file" {
		t.Fatalf("occupant content = %q want %q", got, "keep person file")
	}
}
