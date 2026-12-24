//go:build darwin || linux

package fseffect

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	stoppedFolderEnv = "PW_TEST_STOPPED_FOLDER"
	stoppedWriteEnv  = "PW_TEST_STOPPED_WRITE"
	stoppedStageEnv  = "PW_TEST_STOPPED_STAGE"
	stoppedSaveEnv   = "PW_TEST_STOPPED_SAVE"
)

// stoppedWrites end the process in the middle of each kind of write.
var stoppedWrites = map[string]func(t *testing.T, target string){
	"replace": func(t *testing.T, target string) {
		_, err := replaceDocument(t, target, func(now stage) error {
			if now == stageValidated && os.Getenv(stoppedSaveEnv) != "" {
				saveByRename(t, target, "theirs")
			}
			if string(now) == os.Getenv(stoppedStageEnv) {
				os.Exit(0)
			}
			return nil
		})
		t.Fatalf("write was not stopped: %v", err)
	},
	"remove": func(t *testing.T, target string) {
		err := Remove(RemoveRequest{Location: PathLocation(target), BeforeCommit: func(Target) error { os.Exit(0); return nil }})
		t.Fatalf("removal was not stopped: %v", err)
	},
	"link": func(t *testing.T, target string) {
		err := Link(LinkRequest{Location: PathLocation(target), Target: "elsewhere", Replace: true, BeforeCommit: func(Target) error { os.Exit(0); return nil }})
		t.Fatalf("link was not stopped: %v", err)
	},
	"staged": func(t *testing.T, target string) {
		folder, name := filepath.Dir(target), StagedName(filepath.Base(target))
		_, err := HoldStaged(folder, name, filepath.Base(target))
		testutil.FailErr(t, "cover staged file", err)
		saveInPlace(t, filepath.Join(folder, name), "ours")
		os.Exit(0)
	},
	"hard link": func(t *testing.T, target string) {
		err := HardLink(HardLinkRequest{Source: PathLocation(target), Location: PathLocation(target), Replace: true, BeforeCommit: func(Target) error { os.Exit(0); return nil }})
		t.Fatalf("hard link was not stopped: %v", err)
	},
}

func takeAway(t *testing.T, path, _ string) {
	t.Helper()
	testutil.FailErr(t, "remove file", os.Remove(path))
}

func stopWrite(t *testing.T, folder, write string, at stage, save bool) {
	t.Helper()
	child := exec.Command(os.Args[0], "-test.run=^TestSettleStagedAfterAStop$") //nolint:gosec // The test binary runs itself.
	child.Env = append(os.Environ(), stoppedFolderEnv+"="+folder, stoppedWriteEnv+"="+write, stoppedStageEnv+"="+string(at))
	if save {
		child.Env = append(child.Env, stoppedSaveEnv+"=1")
	}
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("stopped write: %v: %s", err, out)
	}
}

// Wherever the app stops in a write, the next start leaves one whole file at
// the name and nothing beside it. Another program's save is never removed.
func TestSettleStagedAfterAStop(t *testing.T) {
	if folder := os.Getenv(stoppedFolderEnv); folder != "" {
		state := filepath.Join(folder, "state")
		_, err := KeepStagedNotes(filepath.Join(state, "staged"), state)
		testutil.FailErr(t, "keep notes", err)
		stoppedWrites[os.Getenv(stoppedWriteEnv)](t, filepath.Join(folder, "project", "document.txt"))
	}
	for _, tc := range []struct {
		name  string
		write string
		at    stage
		save  bool
		after func(*testing.T, string, string)
		want  string
		kept  bool
	}{
		{name: "created", write: "replace", at: stageCreated, want: "before"},
		{name: "written", write: "replace", at: stageWritten, want: "before"},
		{name: "mode set", write: "replace", at: stageModeSet, want: "before"},
		{name: "synchronized", write: "replace", at: stageFileSynced, want: "before"},
		{name: "closed", write: "replace", at: stageFileClosed, want: "before"},
		{name: "compared", write: "replace", at: stageValidated, want: "before"},
		{name: "exchanged", write: "replace", at: stageExchanged, want: "before"},
		{name: "another save came out", write: "replace", at: stageExchanged, save: true, want: "theirs"},
		{name: "another save goes back", write: "replace", at: stagePuttingBack, save: true, want: "theirs"},
		{name: "ours removed meanwhile", write: "replace", at: stageExchanged, save: true, after: takeAway, want: "theirs"},
		{name: "ours edited meanwhile", write: "replace", at: stageExchanged, save: true, after: saveInPlace, want: "after", kept: true},
		{name: "a newer save stands there", write: "replace", at: stageExchanged, save: true, after: saveByRename, want: "after", kept: true},
		{name: "published", write: "replace", at: stageRenamed, want: "ours"},
		{name: "folder synchronized", write: "replace", at: stageDirSynced, want: "ours"},
		{name: "verified", write: "replace", at: stageVerified, want: "ours"},
		{name: "staged by a caller", write: "staged", want: "before"},
		{name: "removal", write: "remove", want: "before"},
		{name: "removal and a newer save", write: "remove", after: saveByRename, want: "after", kept: true},
		{name: "link", write: "link", want: "before"},
		{name: "hard link", write: "hard link", want: "before"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			folder := t.TempDir()
			project, notes := filepath.Join(folder, "project"), filepath.Join(folder, "state", "staged")
			testutil.FailErr(t, "create project", os.Mkdir(project, 0o700))
			target := filepath.Join(project, "document.txt")
			saveInPlace(t, target, "before")
			stopWrite(t, folder, tc.write, tc.at, tc.save)
			if tc.after != nil {
				tc.after(t, target, "after")
			}
			kept, err := SettleStaged(notes)
			testutil.FailErr(t, "settle", err)
			if body, err := os.ReadFile(target); err != nil || string(body) != tc.want {
				t.Fatalf("file = %q, %v, want %q", body, err, tc.want)
			}
			entries, err := os.ReadDir(project)
			testutil.FailErr(t, "list project", err)
			if tc.kept != (len(kept) == 1) || len(entries) != 1+len(kept) {
				t.Fatalf("kept %v, project holds %v", kept, entries)
			}
			for _, file := range kept {
				if body, err := os.ReadFile(file.Path); err != nil || string(body) == "" || string(body) == "ours" || file.Target != target {
					t.Fatalf("kept %+v = %q, %v", file, body, err)
				}
			}
			again, err := SettleStaged(notes)
			if err != nil || !slices.Equal(again, kept) {
				t.Fatalf("second settlement = %v, %v, want %v", again, err, kept)
			}
			for _, file := range kept {
				testutil.FailErr(t, "remove kept file", os.Remove(file.Path))
			}
			if left, err := SettleStaged(notes); err != nil || len(left) != 0 {
				t.Fatalf("settlement after the kept file is gone = %v, %v", left, err)
			}
			if files, err := os.ReadDir(notes); err != nil || len(files) != 0 {
				t.Fatalf("notes left = %v, %v", files, err)
			}
		})
	}
}

// A note whose folder is away, such as on a volume that is not mounted, waits.
func TestSettleStagedWaitsForItsFolder(t *testing.T) {
	folder := t.TempDir()
	project, away, notes := filepath.Join(folder, "project"), filepath.Join(folder, "away"), filepath.Join(folder, "state", "staged")
	testutil.FailErr(t, "create project", os.Mkdir(project, 0o700))
	saveInPlace(t, filepath.Join(project, "document.txt"), "before")
	stopWrite(t, folder, "replace", stageWritten, false)
	testutil.FailErr(t, "take folder away", os.Rename(project, away))
	if kept, err := SettleStaged(notes); err != nil || len(kept) != 0 {
		t.Fatalf("settle without the folder = %v, %v", kept, err)
	}
	testutil.FailErr(t, "bring folder back", os.Rename(away, project))
	_, err := SettleStaged(notes)
	testutil.FailErr(t, "settle", err)
	assertNoStagedSiblings(t, project)
}

// An engine that still runs keeps its hidden files.
func TestSettleStagedLeavesARunningEngineAlone(t *testing.T) {
	folder := t.TempDir()
	notes, project := filepath.Join(folder, "state", "staged"), filepath.Join(folder, "project")
	testutil.FailErr(t, "create project", os.Mkdir(project, 0o700))
	end, err := KeepStagedNotes(notes, filepath.Join(folder, "state"))
	testutil.FailErr(t, "keep notes", err)
	t.Cleanup(func() { testutil.FailErr(t, "end notes", end()) })
	target := filepath.Join(project, "document.txt")
	stop := errors.New("stop")
	_, err = replaceDocument(t, target, func(now stage) error {
		if now != stageWritten {
			return nil
		}
		_, err := SettleStaged(notes)
		testutil.FailErr(t, "settle beside a running write", err)
		if entries, err := os.ReadDir(project); err != nil || len(entries) != 1 {
			t.Errorf("project holds %v, %v", entries, err)
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("write = %v", err)
	}
}
