package scratch_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFailedHandoverLeavesNothingStaged(t *testing.T) {
	state := t.TempDir()
	folders := scratch.New(state)
	folders.BindNames(sessionNames{sessions: map[string]string{"giver": "id"}})
	dirs, err := folders.Ensure("giver")
	testutil.FailErr(t, "prepare scratch", err)
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dirs.Scratch, "first"), []byte("text"), 0o600))
	err = folders.StageHandover(t.Context(), "id", "job", []scratch.HandoverEntry{{Name: "first", Source: "first"}, {Name: "second", Source: "second"}})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stage = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(state, enginepaths.ScratchHandoverDirName, "job")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("partial copy remains: %v", err)
	}
}
