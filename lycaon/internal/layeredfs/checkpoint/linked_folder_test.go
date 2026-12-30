package checkpoint

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func inPrimary(rel string) layeredfs.QualifiedPath {
	return layeredfs.QualifiedPath{RootID: "primary", Rel: filepath.FromSlash(rel)}
}

func writeChange(rel, body string) PlannedChange {
	return PlannedChange{Path: inPrimary(rel), Action: ActionWriteRegular, Mode: 0o640, MergedBytes: []byte(body)}
}

func deleteChange(rel string) PlannedChange {
	return PlannedChange{Path: inPrimary(rel), Action: ActionDelete}
}

// seedProject creates files by path, and links for the bodies that start with "-> ".
func seedProject(t *testing.T, files map[string]string) string {
	t.Helper()
	primary := t.TempDir()
	for rel, body := range files {
		path := filepath.Join(primary, filepath.FromSlash(rel))
		testutil.FailErr(t, "create folder of "+rel, os.MkdirAll(filepath.Dir(path), 0o755))
		if target, link := cutLink(body); link {
			testutil.FailErr(t, "link "+rel, os.Symlink(target, path))
			continue
		}
		testutil.FailErr(t, "write "+rel, os.WriteFile(path, []byte(body), 0o640))
	}
	return primary
}

func cutLink(body string) (string, bool) {
	const mark = "-> "
	if len(body) > len(mark) && body[:len(mark)] == mark {
		return body[len(mark):], true
	}
	return "", false
}

// projectState names every entry of a project with its content and, for files, its identity.
func projectState(t *testing.T, primary string, identity bool) []string {
	t.Helper()
	var state []string
	testutil.FailErr(t, "walk project", filepath.WalkDir(primary, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		line := path + " " + info.Mode().String()
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			line += " -> " + target
		case info.Mode().IsRegular():
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			line += fmt.Sprintf(" %q", body)
			if identity {
				line += fmt.Sprintf(" %d", info.Sys().(*syscall.Stat_t).Ino)
			}
		}
		state = append(state, line)
		return nil
	}))
	return state
}

// A file reached through a link is one file, whatever the links between: a landing writes it once
// where it lies, and undoing the landing leaves the project as it was.
func TestLandingThroughLinkedFolders(t *testing.T) {
	unavailable := func(fseffect.HardLinkRequest) error { return syscall.EXDEV }
	for _, layout := range []struct {
		name  string
		files map[string]string
	}{
		{"one link", map[string]string{"real/a": "a", "real/b": "b", "linked": "-> real"}},
		{"nested links", map[string]string{"far/deep/a": "a", "far/deep/b": "b", "near/inner": "-> ../far/deep", "linked": "-> near/inner"}},
		{"chained links", map[string]string{"real/a": "a", "real/b": "b", "second": "-> real", "first": "-> second", "linked": "-> first"}},
	} {
		for _, retain := range []func(fseffect.HardLinkRequest) error{nil, unavailable} {
			t.Run(fmt.Sprintf("%s, originals on another volume %v", layout.name, retain != nil), func(t *testing.T) {
				primary := seedProject(t, layout.files)
				changes := []PlannedChange{writeChange("linked/a", "landed"), deleteChange("linked/b"), writeChange("linked/sub/new", "added")}
				folder, err := filepath.EvalSymlinks(filepath.Join(primary, "linked"))
				testutil.FailErr(t, "find folder", err)
				if retain == nil {
					testutil.FailErr(t, "second name", os.Link(filepath.Join(folder, "a"), filepath.Join(folder, "alias")))
					changes = append(changes, writeChange("linked/alias", "landed too"))
				}
				testutil.FailErr(t, "protect folder", os.Chmod(folder, 0o500))
				t.Cleanup(func() { _ = os.Chmod(folder, 0o700) })
				before := projectState(t, primary, retain == nil)
				dir := filepath.Join(t.TempDir(), "tx")
				txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "linked", RetainLink: retain})
				testutil.FailErr(t, "begin", err)
				testutil.FailErr(t, "apply", txn.ApplyChanges(t.Context(), map[string]string{"primary": primary}, changes, nil))
				for rel, want := range map[string]string{"linked/a": "landed", "linked/sub/new": "added"} {
					if got, err := os.ReadFile(filepath.Join(primary, rel)); err != nil || string(got) != want {
						t.Fatalf("%s landed as %q, %v", rel, got, err)
					}
				}
				testutil.FailErr(t, "recover", recoverDir(t, dir))
				if after := projectState(t, primary, retain == nil); !slices.Equal(before, after) {
					t.Fatalf("recovered project\n%v\nwas\n%v", after, before)
				}
			})
		}
	}
}

// Without its inode, a file with a second name outside the project cannot be put back as the same
// file, so the landing stops before it changes anything.
func TestLandingKeepsASecondNameOutsideTheProject(t *testing.T) {
	for _, rel := range []string{"real/a", "linked/a"} {
		t.Run(rel, func(t *testing.T) {
			primary := seedProject(t, map[string]string{"real/a": "a", "linked": "-> real"})
			testutil.FailErr(t, "link outside", os.Link(filepath.Join(primary, "real", "a"), filepath.Join(t.TempDir(), "outside")))
			before := projectState(t, primary, true)
			txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "outside",
				RetainLink: func(fseffect.HardLinkRequest) error { return syscall.EXDEV }})
			testutil.FailErr(t, "begin", err)
			if err := txn.ApplyChanges(t.Context(), map[string]string{"primary": primary}, []PlannedChange{writeChange(rel, "landed")}, nil); err == nil {
				t.Fatal("the landing went ahead without a way to restore the second name")
			}
			if after := projectState(t, primary, true); !slices.Equal(before, after) {
				t.Fatalf("refused landing left\n%v\nwas\n%v", after, before)
			}
		})
	}
}

// volumeAnswer is what a volume says of how a folder compares names, and whether it says so.
type volumeAnswer func(dir string) (layeredfs.NameFolding, bool)

type workerEdit struct {
	rel, body string // an empty body deletes the file
}

// previewAfterLinking publishes a worker's edits of a project, lets the project change, and
// previews the landing.
func previewAfterLinking(t *testing.T, primary string, edits []workerEdit, change func()) (*Promoter, *PromotionPreview) {
	t.Helper()
	core, err := layeredfs.New(layeredfs.Config{ViewID: "linked-view", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}}})
	testutil.FailErr(t, "new core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	for _, edit := range edits {
		if edit.body == "" {
			testutil.FailErr(t, "worker delete "+edit.rel, core.Unlink(inPrimary(edit.rel), false))
			continue
		}
		_, err := core.WriteFile(inPrimary(edit.rel), []byte(edit.body), 0o640)
		testutil.FailErr(t, "worker write "+edit.rel, err)
	}
	return previewView(t, core, primary, change)
}

func previewView(t *testing.T, core *layeredfs.Core, primary string, change func()) (*Promoter, *PromotionPreview) {
	t.Helper()
	return previewRoots(t, core, map[string]string{"primary": primary}, nil, change)
}

// previewRoots previews with a volume that says of itself what folding does, or what it says.
func previewRoots(t *testing.T, core *layeredfs.Core, roots map[string]string, folding volumeAnswer, change func()) (*Promoter, *PromotionPreview) {
	t.Helper()
	store, err := NewStore(t.TempDir())
	testutil.FailErr(t, "new store", err)
	publisher, err := NewPublisher(PublisherConfig{Core: core, Store: store, WorkerID: "w1", TaskID: "t1", ProjectID: "p1"})
	testutil.FailErr(t, "publisher", err)
	_, err = publisher.Publish(t.Context(), PublishRequest{CheckpointID: "cp-linked", Trigger: TriggerWorkerCompletion})
	testutil.FailErr(t, "publish", err)
	change()
	promoter, err := NewPromoter(PromoterConfig{Store: store, TargetRoots: roots, PrimaryRoot: "primary"})
	testutil.FailErr(t, "promoter", err)
	promoter.targets.folding = folding
	preview, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "cp-linked"})
	testutil.FailErr(t, "preview", err)
	return promoter, preview
}

// While a worker edits two folders, the project replaces one with a link to the other. The preview
// and the landing agree on whether both results fit the one file that is left.
func TestTwoPathsToOneFile(t *testing.T) {
	for _, test := range []struct {
		name     string
		edits    []workerEdit
		conflict bool
	}{
		{"two contents", []workerEdit{{"new/a", "one"}, {"old/a", "two"}}, true},
		{"edited and deleted", []workerEdit{{"new/a", "one"}, {"old/a", ""}}, true},
		{"deleted and edited", []workerEdit{{"new/a", ""}, {"old/a", "two"}}, true},
		{"one content", []workerEdit{{"new/a", "same"}, {"old/a", "same"}}, false},
		{"deleted twice", []workerEdit{{"new/a", ""}, {"old/a", ""}}, false},
		{"one path", []workerEdit{{"old/a", "two"}}, false},
	} {
		for _, linked := range []string{"old", "new"} {
			t.Run(test.name+", "+linked+" becomes the link", func(t *testing.T) {
				primary := seedProject(t, map[string]string{"new/a": "base", "old/a": "base"})
				target := map[string]string{"old": "new", "new": "old"}[linked]
				promoter, preview := previewAfterLinking(t, primary, test.edits, func() {
					testutil.FailErr(t, "remove folder", os.RemoveAll(filepath.Join(primary, linked)))
					testutil.FailErr(t, "link folder", os.Symlink(target, filepath.Join(primary, linked)))
				})
				before := projectState(t, primary, true)
				if got := len(preview.Conflicts) > 0; got != test.conflict {
					t.Errorf("preview conflicts = %+v, want a conflict %v", preview.Conflicts, test.conflict)
				}
				if test.conflict {
					// The transaction decides the same without the preview's help.
					var changes []PlannedChange
					for _, edit := range test.edits {
						if edit.body == "" {
							changes = append(changes, deleteChange(edit.rel))
						} else {
							changes = append(changes, writeChange(edit.rel, edit.body))
						}
					}
					dir := filepath.Join(t.TempDir(), "tx")
					txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "two-paths"})
					testutil.FailErr(t, "begin", err)
					if err := txn.ApplyChanges(t.Context(), map[string]string{"primary": primary}, changes, nil); err == nil {
						t.Fatal("two different changes to one file landed")
					}
					if after := projectState(t, primary, true); !slices.Equal(before, after) {
						t.Fatalf("refused landing left\n%v\nwas\n%v", after, before)
					}
					if _, err := os.Lstat(filepath.Join(dir, transactionJournalName)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("refused landing stays unfinished: %v", err)
					}
					return
				}
				_, err := promoteAndCommit(t, promoter, ApplyRequest{Preview: preview})
				testutil.FailErr(t, "land what the preview allowed", err)
				want := test.edits[0].body
				got, err := os.ReadFile(filepath.Join(primary, target, "a"))
				if want == "" {
					if !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("deleted file is %q, %v", got, err)
					}
				} else if err != nil || string(got) != want {
					t.Fatalf("landed %q, %v", got, err)
				}
			})
		}
	}
}

// What is kept stays, also where the result reaches it by another path: through a link that the
// project made meanwhile, or through a second root.
func TestKeptFileReachedByAnotherPath(t *testing.T) {
	keep, apply := ConflictResolution{Choice: ResolutionKeepTarget}, ConflictResolution{Choice: ResolutionApplyWorker}
	inLib := layeredfs.QualifiedPath{RootID: "lib", Rel: "a"}
	type choices = map[layeredfs.QualifiedPath]ConflictResolution
	for _, test := range []struct {
		name string
		// edited are the worker's files; removed says that it deleted the folder lib.
		edited   []layeredfs.QualifiedPath
		removed  bool
		link     bool
		choices  choices
		conflict bool
		want     string
	}{
		{name: "edited behind the link", edited: []layeredfs.QualifiedPath{inPrimary("lib/a"), inPrimary("old/a")}, link: true,
			choices: choices{inPrimary("old/a"): keep}, conflict: true},
		{name: "edited behind the link, and that chosen", edited: []layeredfs.QualifiedPath{inPrimary("lib/a"), inPrimary("old/a")}, link: true,
			choices: choices{inPrimary("old/a"): keep, inPrimary("lib/a"): apply}, want: "worker"},
		{name: "folder removed behind the link", edited: []layeredfs.QualifiedPath{inPrimary("old/a")}, removed: true, link: true,
			choices: choices{inPrimary("old/a"): keep, inPrimary("lib/a"): keep}, want: "base"},
		{name: "edited in the second root", edited: []layeredfs.QualifiedPath{inPrimary("lib/a"), inLib},
			choices: choices{inLib: keep}, conflict: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			primary := seedProject(t, map[string]string{"lib/a": "base", "old/a": "base"})
			roots := map[string]string{"primary": primary, "lib": filepath.Join(primary, "lib")}
			core, err := layeredfs.New(layeredfs.Config{ViewID: "kept-view", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{
				{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}, {ID: "lib", Label: "lib", TrunkPath: roots["lib"]},
			}})
			testutil.FailErr(t, "new core", err)
			t.Cleanup(func() { _ = core.ReleaseView() })
			for _, path := range test.edited {
				_, err := core.WriteFile(path, []byte("worker"), 0o640)
				testutil.FailErr(t, "worker write", err)
			}
			if test.removed {
				testutil.FailErr(t, "worker deletes file", core.Unlink(inPrimary("lib/a"), false))
				testutil.FailErr(t, "worker deletes folder", core.Unlink(inPrimary("lib"), true))
			}
			promoter, _ := previewRoots(t, core, roots, nil, func() {
				if test.link {
					testutil.FailErr(t, "remove folder", os.RemoveAll(filepath.Join(primary, "old")))
					testutil.FailErr(t, "link folder", os.Symlink("lib", filepath.Join(primary, "old")))
				}
			})
			preview, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "cp-linked", Resolutions: test.choices})
			testutil.FailErr(t, "preview with choices", err)
			if got := len(preview.Conflicts) > 0; got != test.conflict {
				t.Fatalf("conflicts = %+v, want one %v", preview.Conflicts, test.conflict)
			}
			if test.conflict {
				return
			}
			_, err = promoteAndCommit(t, promoter, ApplyRequest{Preview: preview})
			testutil.FailErr(t, "land", err)
			if got, err := os.ReadFile(filepath.Join(primary, "lib", "a")); err != nil || string(got) != test.want {
				t.Fatalf("the file is %q, %v, want %q", got, err, test.want)
			}
		})
	}
}

// A transaction has one before-image of each target, so it takes one set of changes. More are
// refused before anything is written, and the project is as it was before the first.
func TestTransactionTakesOneSetOfChanges(t *testing.T) {
	primary := seedProject(t, map[string]string{"a": "base", "b": "base"})
	before := projectState(t, primary, true)
	txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "once"})
	testutil.FailErr(t, "begin", err)
	roots := map[string]string{"primary": primary}
	testutil.FailErr(t, "land", txn.ApplyChanges(t.Context(), roots, []PlannedChange{writeChange("a", "landed")}, nil))
	if err := txn.ApplyChanges(t.Context(), roots, []PlannedChange{writeChange("b", "more")}, nil); err == nil {
		t.Fatal("a second set of changes landed")
	}
	if after := projectState(t, primary, true); !slices.Equal(before, after) {
		t.Fatalf("the project is left as\n%v\nwas\n%v", after, before)
	}
}

// A folder removed under one path takes away what another path adds to it, in either order.
func TestRemovedFolderSharedByTwoPaths(t *testing.T) {
	for _, changes := range [][]PlannedChange{
		{writeChange("linked/new", "added"), deleteChange("real")},
		{deleteChange("real"), writeChange("linked/new", "added")},
	} {
		primary := seedProject(t, map[string]string{"real/a": "a", "linked": "-> real"})
		shared, err := FindSharedTargets(map[string]string{"primary": primary}, changes)
		testutil.FailErr(t, "find shared targets", err)
		if len(shared) != 1 {
			t.Fatalf("shared targets = %+v", shared)
		}
	}
}

// A worker that replaces a linked folder with a folder of its own changes the files in that folder,
// not the ones the link led to.
func TestLandingReplacesALinkWithAFolder(t *testing.T) {
	for _, body := range []string{"the same", "different"} {
		t.Run(body, func(t *testing.T) {
			primary := seedProject(t, map[string]string{"real/a": "the same", "linked": "-> real"})
			before := projectState(t, primary, true)
			core, err := layeredfs.New(layeredfs.Config{ViewID: "replace-view", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}}})
			testutil.FailErr(t, "new core", err)
			t.Cleanup(func() { _ = core.ReleaseView() })
			testutil.FailErr(t, "worker removes link", core.Unlink(inPrimary("linked"), false))
			_, err = core.Mkdir(inPrimary("linked"), 0o755)
			testutil.FailErr(t, "worker creates folder", err)
			_, err = core.WriteFile(inPrimary("linked/a"), []byte(body), 0o640)
			testutil.FailErr(t, "worker writes file", err)
			promoter, preview := previewView(t, core, primary, func() {})
			if len(preview.Conflicts) > 0 {
				t.Fatalf("preview conflicts = %+v", preview.Conflicts)
			}
			dir := filepath.Join(t.TempDir(), "tx")
			txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "replace"})
			testutil.FailErr(t, "begin", err)
			_, err = txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview})
			testutil.FailErr(t, "land", err)
			for rel, want := range map[string]string{"linked/a": body, "real/a": "the same"} {
				if got, err := os.ReadFile(filepath.Join(primary, rel)); err != nil || string(got) != want {
					t.Fatalf("%s landed as %q, %v", rel, got, err)
				}
			}
			testutil.FailErr(t, "recover", recoverDir(t, dir))
			if after := projectState(t, primary, true); !slices.Equal(before, after) {
				t.Fatalf("recovered project\n%v\nwas\n%v", after, before)
			}
		})
	}
}

// A folder that a link leads out of the project to is no target.
func TestLandingRefusesAFolderOutsideTheProject(t *testing.T) {
	outside := t.TempDir()
	// Beside the project, so that the relative link is a real way out.
	for _, link := range []string{outside, "../" + filepath.Base(outside)} {
		primary := seedProject(t, map[string]string{"kept": "a", "linked": "-> " + link})
		txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "outside"})
		testutil.FailErr(t, "begin", err)
		if err := txn.ApplyChanges(t.Context(), map[string]string{"primary": primary}, []PlannedChange{writeChange("linked/a", "landed")}, nil); err == nil {
			t.Fatalf("a change landed through %s", link)
		}
		if left, err := os.ReadDir(outside); err != nil || len(left) > 0 {
			t.Fatalf("outside folder holds %v, %v", left, err)
		}
	}
}

// A root inside another root has its files in both. A landing takes them for one file, so two
// different changes are refused before anything is written and equal ones land once.
func TestOneFileInTwoNestedRoots(t *testing.T) {
	inLib := layeredfs.QualifiedPath{RootID: "lib", Rel: "x"}
	for _, test := range []struct{ name, outer, inner, want string }{
		{"two contents", "one", "two", ""},
		{"edited and deleted", "one", "", ""},
		{"one content", "same", "same", "same"},
	} {
		t.Run(test.name, func(t *testing.T) {
			primary := seedProject(t, map[string]string{"lib/x": "base", "y": "kept"})
			roots := map[string]string{"primary": primary, "lib": filepath.Join(primary, "lib")}
			core, err := layeredfs.New(layeredfs.Config{ViewID: "nested-view", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{
				{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}, {ID: "lib", Label: "lib", TrunkPath: roots["lib"]},
			}})
			testutil.FailErr(t, "new core", err)
			t.Cleanup(func() { _ = core.ReleaseView() })
			for path, body := range map[layeredfs.QualifiedPath]string{inPrimary("lib/x"): test.outer, inLib: test.inner} {
				if body == "" {
					testutil.FailErr(t, "worker delete", core.Unlink(path, false))
					continue
				}
				_, err := core.WriteFile(path, []byte(body), 0o640)
				testutil.FailErr(t, "worker write", err)
			}
			promoter, preview := previewRoots(t, core, roots, nil, func() {})
			if got := len(preview.Conflicts) > 0; got != (test.want == "") {
				t.Errorf("preview conflicts = %+v", preview.Conflicts)
			}
			before := projectState(t, primary, true)
			dir := filepath.Join(t.TempDir(), "tx")
			txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "nested"})
			testutil.FailErr(t, "begin", err)
			if test.want != "" {
				_, err = txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview})
				testutil.FailErr(t, "land", err)
				if got, err := os.ReadFile(filepath.Join(primary, "lib", "x")); err != nil || string(got) != test.want {
					t.Fatalf("landed %q, %v", got, err)
				}
				testutil.FailErr(t, "recover", recoverDir(t, dir))
			} else {
				inner := PlannedChange{Path: inLib, Action: ActionDelete}
				if test.inner != "" {
					inner = PlannedChange{Path: inLib, Action: ActionWriteRegular, Mode: 0o640, MergedBytes: []byte(test.inner)}
				}
				if err := txn.ApplyChanges(t.Context(), roots, []PlannedChange{writeChange("lib/x", test.outer), inner}, nil); !errors.Is(err, ErrSharedTarget) {
					t.Errorf("landing = %v", err)
				}
			}
			if after := projectState(t, primary, true); !slices.Equal(before, after) {
				t.Errorf("the project is left as\n%v\nwas\n%v", after, before)
			}
			if _, err := os.Lstat(filepath.Join(dir, transactionJournalName)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the landing stays unfinished: %v", err)
			}
		})
	}
}

// A folder that holds another root goes with what that root deletes in it, once.
func TestRemovedFolderTakesTheRootInItAlong(t *testing.T) {
	primary := seedProject(t, map[string]string{"dir/lib/x": "base", "y": "kept"})
	roots := map[string]string{"primary": primary, "lib": filepath.Join(primary, "dir", "lib")}
	before := projectState(t, primary, true)
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		deletions := []PlannedChange{{Path: layeredfs.QualifiedPath{RootID: "lib", Rel: "x"}, Action: ActionDelete}, deleteChange("dir")}
		dir := filepath.Join(t.TempDir(), "tx")
		txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "outer"})
		testutil.FailErr(t, "begin", err)
		testutil.FailErr(t, "land", txn.ApplyChanges(t.Context(), roots, []PlannedChange{deletions[order[0]], deletions[order[1]]}, nil))
		if _, err := os.Lstat(filepath.Join(primary, "dir")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the folder is still there: %v", err)
		}
		testutil.FailErr(t, "undo", txn.Rollback(t.Context()))
		if after := projectState(t, primary, true); !slices.Equal(before, after) {
			t.Fatalf("undone landing left\n%v\nwas\n%v", after, before)
		}
	}
}

// A worker's folder can become a link, with the files of the folder gone.
func TestLandingReplacesAFolderWithALink(t *testing.T) {
	primary := seedProject(t, map[string]string{"real/a": "a", "old/a": "a"})
	before := projectState(t, primary, true)
	core, err := layeredfs.New(layeredfs.Config{ViewID: "to-link-view", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}}})
	testutil.FailErr(t, "new core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	testutil.FailErr(t, "worker removes file", core.Unlink(inPrimary("old/a"), false))
	testutil.FailErr(t, "worker removes folder", core.Unlink(inPrimary("old"), true))
	_, err = core.Symlink("real", inPrimary("old"))
	testutil.FailErr(t, "worker links folder", err)
	promoter, preview := previewView(t, core, primary, func() {})
	if len(preview.Conflicts) > 0 {
		t.Fatalf("preview conflicts = %+v", preview.Conflicts)
	}
	dir := filepath.Join(t.TempDir(), "tx")
	txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "to-link"})
	testutil.FailErr(t, "begin", err)
	_, err = txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview})
	testutil.FailErr(t, "land", err)
	if target, err := os.Readlink(filepath.Join(primary, "old")); err != nil || target != "real" {
		t.Fatalf("landed link = %q, %v", target, err)
	}
	if body, err := os.ReadFile(filepath.Join(primary, "real", "a")); err != nil || string(body) != "a" {
		t.Errorf("file behind replacement link: %q, %v", body, err)
	}
	testutil.FailErr(t, "recover", recoverDir(t, dir))
	if after := projectState(t, primary, true); !slices.Equal(before, after) {
		t.Fatalf("recovered project\n%v\nwas\n%v", after, before)
	}
}
