package scratch_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSessionOutputHasIndependentStorageAndOneCleanupLifetime(t *testing.T) {
	state := t.TempDir()
	folders := scratch.New(state)
	dirs, err := folders.Ensure("chat")
	testutil.FailErr(t, "prepare session capabilities", err)
	if dirs.Output != enginepaths.SessionOutputUnder(fspath.CanonicalPath(state), "chat") || dirs.Output == dirs.Scratch || strings.HasPrefix(dirs.Output, dirs.Scratch+string(filepath.Separator)) {
		t.Fatalf("directories=%+v", dirs)
	}
	info, err := os.Stat(dirs.Output)
	testutil.FailErr(t, "output exists before publication", err)
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Fatalf("output directory mode=%v", info.Mode())
	}
	testutil.FailErr(t, "write scratch file", os.WriteFile(filepath.Join(dirs.Scratch, "note.txt"), []byte("tmp\n"), 0o600))
	testutil.FailErr(t, "publish output", scratch.PublishCommandOutput(dirs.Output, scratch.CommandOutput{ProgramID: "program", Stream: "stdout"}, strings.NewReader("saved\n")))
	testutil.FailErr(t, "publish result output", scratch.PublishResultOutput(dirs.Output, scratch.ResultOutput{HostID: "res-1", Extension: "json"}, strings.NewReader(`{"ok":true}`)))
	bytes, err := os.ReadFile(filepath.Join(dirs.Output, "program.stdout"))
	testutil.FailErr(t, "read published copy", err)
	if string(bytes) != "saved\n" {
		t.Fatalf("copy=%q", bytes)
	}
	resBytes, err := os.ReadFile(filepath.Join(dirs.Output, "results", "res-1", "body.json"))
	testutil.FailErr(t, "read published result copy", err)
	if string(resBytes) != `{"ok":true}` {
		t.Fatalf("result copy=%q", resBytes)
	}
	present, size, err := folders.Inventory(t.Context())
	testutil.FailErr(t, "inventory scratch area", err)
	if !present || size != 4 {
		t.Fatalf("inventory=%v/%d", present, size)
	}
	holds, releases := 0, 0
	kept, err := folders.Reclaim(t.Context(), func(id string) (func(), bool) {
		holds++
		if id != "chat" {
			t.Fatalf("wrong session %q", id)
		}
		return func() { releases++ }, true
	})
	testutil.FailErr(t, "reclaim scratch only", err)
	if len(kept) != 0 || holds != 1 || releases != 1 {
		t.Fatalf("cleanup kept=%v holds=%d releases=%d", kept, holds, releases)
	}
	if _, err := os.Stat(dirs.Scratch); !os.IsNotExist(err) {
		t.Fatalf("scratch folder survived reclaim: %q %v", dirs.Scratch, err)
	}
	// Scratch clearing must not touch host-owned output views.
	if _, err := os.Stat(filepath.Join(dirs.Output, "program.stdout")); err != nil {
		t.Fatalf("command output view was removed by scratch reclaim: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirs.Output, "results", "res-1", "body.json")); err != nil {
		t.Fatalf("result output view was removed by scratch reclaim: %v", err)
	}
	// Session deletion removes both scratch and output views.
	testutil.FailErr(t, "remove session folders", folders.Remove("chat"))
	for _, dir := range []string{dirs.Scratch, dirs.Output} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("session folder survived deletion: %q %v", dir, err)
		}
	}
}

func TestOutputPreparationRefusesLinkedFolderOrParent(t *testing.T) {
	for _, leaf := range []bool{false, true} {
		t.Run(map[bool]string{false: "parent", true: "session"}[leaf], func(t *testing.T) {
			state, outside := t.TempDir(), t.TempDir()
			parent := enginepaths.SessionOutputRootUnder(state)
			link := parent
			if leaf {
				testutil.FailErr(t, "output parent", os.Mkdir(parent, 0700))
				link = filepath.Join(parent, "chat")
			}
			testutil.FailErr(t, "plant output link", os.Symlink(outside, link))
			if _, err := scratch.New(state).Ensure("chat"); err == nil {
				t.Fatal("output capability followed a link")
			}
			entries, err := os.ReadDir(outside)
			testutil.FailErr(t, "outside storage", err)
			if len(entries) != 0 {
				t.Fatalf("wrote through planted link: %v", entries)
			}
		})
	}
}

type staticNames map[string]string

func (m staticNames) NameFor(_ context.Context, id string) (string, bool, error) {
	name, ok := m[id]
	return name, ok, nil
}

func (m staticNames) SessionFor(_ context.Context, name string) (string, bool, error) {
	for id, candidate := range m {
		if candidate == name {
			return id, true, nil
		}
	}
	return "", false, nil
}

func TestDirectoriesForReadsCanonicalPathsWithoutCreatingFolders(t *testing.T) {
	state := t.TempDir()
	folders := scratch.New(state)
	folders.BindNames(staticNames{"sess-1": "sess-alpha"})

	areas, err := folders.SessionAreasFor(t.Context(), "sess-1")
	testutil.FailErr(t, "lookup session areas", err)
	canonState := fspath.CanonicalPath(state)
	wantScratch := enginepaths.SessionScratchUnder(canonState, "sess-alpha")
	wantOutput := enginepaths.SessionOutputUnder(canonState, "sess-alpha")
	if areas.Scratch != wantScratch || areas.Output != wantOutput {
		t.Fatalf("areas=%+v want scratch=%q output=%q", areas, wantScratch, wantOutput)
	}
	for _, dir := range []string{areas.Scratch, areas.Output} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("read-only lookup created directory %q: %v", dir, err)
		}
	}
}
