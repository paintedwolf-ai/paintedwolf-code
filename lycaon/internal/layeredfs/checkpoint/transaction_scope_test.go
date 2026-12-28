//go:build linux || darwin

package checkpoint

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFolderPermissionScope(t *testing.T) {
	for _, kind := range []string{"links", "folder", "deep", "new child", "foreign child"} {
		t.Run(kind, func(t *testing.T) {
			steps := exerciseScope(t, kind, 0, "commit")
			for i := 0; i <= steps; i++ {
				t.Run(fmt.Sprint(i), func(t *testing.T) { exerciseScope(t, kind, i, "recover") })
			}
			exerciseScope(t, kind, 0, "rollback")
		})
	}
}

func exerciseScope(t *testing.T, kind string, stop int, outcome string) int {
	t.Helper()
	root := seedProject(t, map[string]string{"other": "unchanged"})
	p := func(rel string) string { return filepath.Join(root, rel) }
	write := func(rel, body string) {
		t.Helper()
		testutil.FailErr(t, "seed", os.WriteFile(p(rel), []byte(body), 0640))
	}
	changes := []PlannedChange{{Path: inPrimary("folder"), Action: ActionMkdir, Mode: 0751}}
	switch kind {
	case "links":
		write("a", "original")
		testutil.FailErr(t, "link", os.Link(p("a"), p("b")))
		changes = []PlannedChange{writeChange("a", "first"), writeChange("b", "second")}
		for i := range changes {
			changes[i].Mode = 0
		}
	case "foreign child":
	default:
		testutil.FailErr(t, "folders", os.MkdirAll(p("folder/sub"), 0755))
		testutil.FailErr(t, "mode", os.Chmod(p("folder"), 0755))
		write("folder/sub/file", "original")
		testutil.FailErr(t, "restrict", os.Chmod(p("folder/sub"), 0500))
		defer func() { _ = os.Chmod(p("folder/sub"), 0700) }()
		write("folder/private", "private")
		testutil.FailErr(t, "private", os.Chmod(p("folder/private"), 0))
		if kind == "deep" {
			changes = append(changes, writeChange("folder/sub/file", "new"))
		}
	}
	snapshot := func() []string {
		t.Helper()
		var modes []string
		for _, rel := range []string{"a", "b", "folder/private"} {
			if info, err := os.Stat(p(rel)); err == nil && info.Mode().Perm() == 0 {
				modes = append(modes, rel)
				testutil.FailErr(t, "inspect", os.Chmod(p(rel), 0600))
			}
		}
		defer func() {
			for _, rel := range modes {
				testutil.FailErr(t, "close", os.Chmod(p(rel), 0))
			}
		}()
		return append(projectState(t, root, false), modes...)
	}
	before := snapshot()
	steps := 0
	cfg := TransactionConfig{ID: "scope", Dir: filepath.Join(t.TempDir(), "tx"), Reached: func(TransactionStep, string) error {
		steps++
		if steps == stop {
			panic(errSimulatedCrash)
		}
		return nil
	}}
	var tx *Transaction
	var err error
	apply := func() {
		tx, err = BeginTransaction(cfg)
		testutil.FailErr(t, "begin", err)
		defer tx.targets.releaseRoots()
		testutil.FailErr(t, "apply", tx.ApplyChanges(t.Context(), map[string]string{"primary": root}, changes, nil))
	}
	if stop > 0 {
		crashDuring(t, apply)
	} else {
		apply()
	}
	if outcome == "commit" {
		testutil.FailErr(t, "commit", tx.Commit())
		switch kind {
		case "links":
			if got := snapshot(); len(got) != 6 || !slices.Equal(got[4:], []string{"a", "b"}) {
				t.Fatalf("landed files %v", got)
			}
			for rel, want := range map[string]string{"a": "first", "b": "second"} {
				testutil.FailErr(t, "open", os.Chmod(p(rel), 0600))
				body, err := os.ReadFile(p(rel))
				if err != nil || string(body) != want {
					t.Fatalf("%s: %q %v", rel, body, err)
				}
			}
		default:
			info, err := os.Stat(p("folder"))
			if err != nil || info.Mode().Perm() != 0751 {
				t.Fatalf("landed folder %v %v", info, err)
			}
			if kind != "foreign child" {
				testutil.FailErr(t, "compare original permissions", os.Chmod(p("folder"), 0755))
				if kind == "deep" {
					body, err := os.ReadFile(p("folder/sub/file"))
					if err != nil || string(body) != "new" {
						t.Fatalf("deep: %q %v", body, err)
					}
					write("folder/sub/file", "original")
				}
				if got := snapshot(); !slices.Equal(got, before) {
					t.Fatalf("landed %v want %v", got, before)
				}
			}
		}
		return steps
	}
	foreign := stop == 0 && (kind == "new child" || kind == "foreign child")
	if foreign {
		write("folder/late", "mine")
	}
	if outcome == "rollback" {
		err = tx.Rollback(t.Context())
	} else {
		err = recoverDir(t, cfg.Dir)
	}
	if foreign {
		if body, readErr := os.ReadFile(p("folder/late")); readErr != nil || string(body) != "mine" {
			t.Fatalf("late child %q %v", body, readErr)
		}
		if kind == "foreign child" {
			if err == nil {
				t.Fatal("removed folder containing a foreign child")
			}
			return steps
		}
		testutil.FailErr(t, "remove late child", os.Remove(p("folder/late")))
	}
	testutil.FailErr(t, "recover", err)
	if got := snapshot(); !slices.Equal(got, before) {
		t.Fatalf("restored %v want %v", got, before)
	}
	if kind == "links" {
		a, err := os.Stat(p("a"))
		testutil.FailErr(t, "a", err)
		b, err := os.Stat(p("b"))
		testutil.FailErr(t, "b", err)
		if !os.SameFile(a, b) {
			t.Fatal("separate files after recovery")
		}
	}
	return steps
}

func TestFolderRemovalAndChildEdit(t *testing.T) {
	for _, action := range []string{"mode", "source", "write"} {
		for _, first := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/delete first %v", action, first), func(t *testing.T) {
				root := seedProject(t, map[string]string{"folder/sub/file": "original", "early": "old"})
				sub := filepath.Join(root, "folder", "sub")
				testutil.FailErr(t, "restrict", os.Chmod(sub, 0500))
				defer func() { _ = os.Chmod(sub, 0700) }()
				before := projectState(t, root, true)
				edit := writeChange("folder/sub/file", "changed")
				switch action {
				case "mode":
					edit = PlannedChange{Path: inPrimary("folder/sub"), Action: ActionMkdir, Mode: 0750}
				case "source":
					src := inPrimary("folder/sub/file")
					edit = PlannedChange{Path: inPrimary("other"), Action: ActionHardLink, HardLinkSource: &src}
				}
				changes := []PlannedChange{edit, deleteChange("folder")}
				if first {
					slices.Reverse(changes)
				}
				roots := map[string]string{"primary": root}
				shared, err := FindSharedTargets(roots, changes)
				if err != nil || len(shared) != 1 || !shared[0].Inside {
					t.Fatalf("shared %v %v", shared, err)
				}
				tx, err := BeginTransaction(TransactionConfig{ID: "removed", Dir: filepath.Join(t.TempDir(), "tx"), Reached: func(step TransactionStep, path string) error {
					if step == StepTargetMutated {
						t.Fatalf("mutated %s", path)
					}
					return nil
				}})
				testutil.FailErr(t, "begin", err)
				err = tx.ApplyChanges(t.Context(), roots, append([]PlannedChange{writeChange("early", "new")}, changes...), nil)
				if !errors.Is(err, ErrSharedTarget) {
					t.Fatalf("apply: %v", err)
				}
				if got := projectState(t, root, true); !slices.Equal(got, before) {
					t.Fatalf("project %v want %v", got, before)
				}
			})
		}
	}
}
