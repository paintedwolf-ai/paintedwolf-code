package checkpoint

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Compare every entry before recovery as well: undo can hide a removal
// which went through the newly installed link.
func TestReplacementAcrossRecovery(t *testing.T) {
	// New symlink permissions depend on the filesystem and the process umask.
	probe := filepath.Join(t.TempDir(), "link")
	testutil.FailErr(t, "probe link permissions", os.Symlink("missing", probe))
	link, err := os.Lstat(probe)
	testutil.FailErr(t, "read link permissions", err)
	for _, shape := range []string{"same", "case", "different", "outside", "missing", "changed", "second", "file", "folder", "empty", "restricted"} {
		for _, order := range []string{"parent first", "child first"} {
			if order == "child first" && (shape == "folder" || shape == "restricted" || shape == "empty") {
				continue
			}
			t.Run(shape+"/"+order, func(t *testing.T) {
				var boundaries int
				exercise := func(t *testing.T, stop int) {
					t.Helper()
					primary := t.TempDir()
					root := primary
					id := "primary"
					roots := map[string]string{id: primary}
					if shape == "second" {
						root = t.TempDir()
						id = "secondary"
						roots[id] = root
					}
					control := seedProject(t, map[string]string{"nested/a": "outside"})
					outside := projectState(t, control, true)
					old := filepath.Join(root, "old")
					real := filepath.Join(root, "real")
					target := "real"
					if shape == "missing" {
						target = "missing"
					}
					if shape == "outside" {
						target = control
					}
					create := shape == "folder" || shape == "empty" || shape == "restricted"
					write := func(dir, body string) {
						t.Helper()
						testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(dir, "nested"), 0755))
						testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, "nested", "a"), []byte(body), 0640))
					}
					if shape == "different" {
						testutil.FailErr(t, "other names", os.Mkdir(real, 0755))
					} else {
						write(real, "untouched")
					}
					if create {
						testutil.FailErr(t, "original link", os.Symlink(target, old))
					} else {
						write(old, "original")
						nested := filepath.Join(old, "nested")
						testutil.FailErr(t, "restrict", os.Chmod(nested, 0500))
						defer func() {
							if info, err := os.Lstat(old); err == nil && info.IsDir() {
								_ = os.Chmod(nested, 0700)
							}
						}()
						testutil.FailErr(t, "mode", os.Chmod(old, 0751))
					}
					before := projectState(t, root, true)
					expected := projectState(t, root, false)
					expected = slices.DeleteFunc(expected, func(line string) bool { return strings.HasPrefix(line, old) })
					replacement := PlannedChange{Action: ActionSymlink, Path: inPrimary("old"), LinkTarget: target, DirectoryReplaced: true}
					changes := []PlannedChange{replacement, deleteChange("old/nested"), deleteChange("old/nested/a")}
					switch {
					case create:
						mode := os.FileMode(0755)
						if shape == "restricted" {
							mode = 0500
						}
						changes = []PlannedChange{{Action: ActionReplaceWithDirectory, Path: inPrimary("old"), Mode: mode, DirectoryReplaced: true}}
						expected = append(expected, old+" "+(mode|os.ModeDir).String())
						if shape != "empty" {
							changes = append(changes, writeChange("old/a", "worker"))
							expected = append(expected, filepath.Join(old, "a")+" "+os.FileMode(0640).String()+" \"worker\"")
						}
					case shape == "file":
						changes[0] = writeChange("old", "worker")
						changes[0].Action = ActionReplaceDirWithRegular
						expected = append(expected, old+" "+os.FileMode(0640).String()+" \"worker\"")
					default:
						expected = append(expected, old+" "+link.Mode().String()+" -> "+target)
					}
					if shape == "case" {
						changes[1].Path = inPrimary("OLD/nested")
						changes[2].Path = inPrimary("Old/nested/a")
					}
					if order == "child first" {
						slices.Reverse(changes)
					}
					if shape == "changed" {
						changes = append(changes, writeChange("real/nested/a", "updated"))
						for i, line := range expected {
							expected[i] = strings.Replace(line, "\"untouched\"", "\"updated\"", 1)
						}
					}
					for i := range changes {
						changes[i].Path.RootID = id
					}
					dir := filepath.Join(t.TempDir(), "tx")
					reached := 0
					ran := func() {
						txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "replacement", Reached: func(step TransactionStep, path string) error {
							reached++
							if reached == stop {
								panic(errSimulatedCrash)
							}
							return nil
						}})
						testutil.FailErr(t, "begin", err)
						if shape == "case" && !layeredfs.ProbeNameFolding(root).Case {
							txn.targets.folding = func(string) (layeredfs.NameFolding, bool) {
								return layeredfs.NameFolding{Case: true, Unicode: true}, true
							}
						}
						testutil.FailErr(t, "apply", txn.ApplyChanges(t.Context(), roots, changes, nil))
					}
					if stop == 0 {
						ran()
						boundaries = reached
						got := projectState(t, root, false)
						slices.Sort(got)
						slices.Sort(expected)
						if !slices.Equal(got, expected) {
							t.Fatalf("after landing %v, want %v", got, expected)
						}
						if got := projectState(t, control, true); !slices.Equal(got, outside) {
							t.Fatalf("outside changed %v", got)
						}
					} else {
						crashDuring(t, ran)
					}
					testutil.FailErr(t, "recover", recoverDir(t, dir))
					if got := projectState(t, root, true); !slices.Equal(got, before) {
						t.Fatalf("after recovery %v, want %v", got, before)
					}
					if got := projectState(t, control, true); !slices.Equal(got, outside) {
						t.Fatalf("outside after recovery %v", got)
					}
				}
				exercise(t, 0)
				for i := 1; i <= boundaries; i++ {
					t.Run(fmt.Sprintf("stop %d", i), func(t *testing.T) { exercise(t, i) })
				}
			})
		}
	}
}

func TestLandingCannotWriteThroughItsOwnLink(t *testing.T) {
	for _, kind := range []string{"write", "folder", "source"} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s reverse %v", kind, reverse), func(t *testing.T) {
				root := seedProject(t, map[string]string{"other/a": "old"})
				roots := map[string]string{"primary": root}
				before := projectState(t, root, true)
				change := writeChange("new/a", "worker")
				switch kind {
				case "folder":
					change.Action = ActionMkdir
				case "source":
					src := change.Path
					change = PlannedChange{Action: ActionHardLink, Path: inPrimary("b"), HardLinkSource: &src}
				}
				changes := []PlannedChange{{Path: inPrimary("new"), Action: ActionSymlink, LinkTarget: "other"}, change}
				if reverse {
					slices.Reverse(changes)
				}
				shared, err := FindSharedTargets(roots, changes)
				testutil.FailErr(t, "check", err)
				if len(shared) == 0 {
					t.Fatal("allowed a change below a new link")
				}
				txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "refuse"})
				testutil.FailErr(t, "begin", err)
				if err := txn.ApplyChanges(t.Context(), roots, changes, nil); !errors.Is(err, ErrSharedTarget) {
					t.Fatalf("apply: %v", err)
				}
				if got := projectState(t, root, true); !slices.Equal(got, before) {
					t.Fatalf("project changed %v", got)
				}
			})
		}
	}
}

func TestKeepOneSideOfFolderReplacement(t *testing.T) {
	for _, keepFolder := range []bool{true, false} {
		t.Run(fmt.Sprintf("keep folder %v", keepFolder), func(t *testing.T) {
			root := seedProject(t, map[string]string{"old/a": "original", "real/a": "unrelated"})
			before := projectState(t, root, true)
			core, err := layeredfs.New(layeredfs.Config{ViewID: "choose", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: root, IsPrimary: true}}})
			testutil.FailErr(t, "view", err)
			t.Cleanup(func() { _ = core.ReleaseView() })
			testutil.FailErr(t, "remove child", core.Unlink(inPrimary("old/a"), false))
			testutil.FailErr(t, "remove parent", core.Unlink(inPrimary("old"), true))
			_, err = core.Symlink("real", inPrimary("old"))
			testutil.FailErr(t, "link", err)
			promoter, _ := previewView(t, core, root, func() {})
			kept, applied := inPrimary("old"), inPrimary("old/a")
			if !keepFolder {
				kept, applied = applied, kept
			}
			preview, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "cp-linked", Resolutions: map[layeredfs.QualifiedPath]ConflictResolution{kept: {Choice: ResolutionKeepTarget}, applied: {Choice: ResolutionApplyWorker}}})
			testutil.FailErr(t, "preview", err)
			if !keepFolder {
				if len(preview.Conflicts) == 0 {
					t.Fatal("a link would remove the kept child")
				}
				if got := projectState(t, root, true); !slices.Equal(got, before) {
					t.Fatalf("refused project: %v", got)
				}
				return
			}
			if len(preview.Conflicts) != 0 {
				t.Fatalf("cannot remove child alone: %+v", preview.Conflicts)
			}
			dir := filepath.Join(t.TempDir(), "tx")
			txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "choice"})
			testutil.FailErr(t, "begin", err)
			_, err = txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview})
			testutil.FailErr(t, "apply", err)
			expected := slices.DeleteFunc(slices.Clone(before), func(line string) bool { return strings.HasPrefix(line, filepath.Join(root, "old", "a")+" ") })
			if got := projectState(t, root, true); !slices.Equal(got, expected) {
				t.Fatalf("landed %v, want %v", got, expected)
			}
			testutil.FailErr(t, "undo", recoverDir(t, dir))
			if got := projectState(t, root, true); !slices.Equal(got, before) {
				t.Fatalf("undo: %v", got)
			}
		})
	}
}
