//go:build darwin || linux

package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
)

// On a volume that ignores case, two spellings are one file. A landing gives the project what the
// worker's view showed, or refuses before it changes anything, and undoing it restores the project.
func TestLandingOnAVolumeThatIgnoresCase(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Folding)
	if ran {
		return
	}
	if !layeredfs.ProbeNameFolding(volume.Dir(t, "probe")).Case {
		t.Skip("this volume does not ignore case")
	}
	for name, answer := range map[string]volumeAnswer{
		"the volume says so":      nil,
		"the volume says nothing": saysNothing,
	} {
		t.Run(name, func(t *testing.T) {
			landInTwoSpellings(t, func(t *testing.T, dir string) string {
				return volume.Dir(t, filepath.Join(strings.ReplaceAll(name, " ", "-"), dir))
			}, answer)
		})
	}
}

func saysNothing(string) (layeredfs.NameFolding, bool) { return layeredfs.NameFolding{}, false }

// Each folder answers for itself whether two spellings are one name. A worker's view that took them
// for two files lands both where they are two, and is refused before anything is written where they
// are one or where nothing says which.
func TestEachFolderAnswersForItsNames(t *testing.T) {
	innerFolds := func(dir string) (layeredfs.NameFolding, bool) {
		folds := strings.Contains(dir, "inner")
		return layeredfs.NameFolding{Case: folds, Unicode: folds}, true
	}
	pairs := [][2]string{{"Name", "name"}, {"caf\u00e9", "cafe\u0301"}, {"\u00c9t\u00e9", "e\u0301te\u0301"}}
	for _, test := range []struct {
		name, folder string
		volume       volumeAnswer
		project      map[string]string
		want         error
	}{
		{"exact folder", "outer", innerFolds, map[string]string{"outer/k": "k"}, nil},
		{"folding folder in an exact one", "outer/inner", innerFolds, map[string]string{"outer/inner/k": "k"}, ErrSharedTarget},
		{"new folder in a folding one", "outer/inner/new", innerFolds, map[string]string{"outer/inner/k": "k"}, ErrSharedTarget},
		{"other names show it", "outer", saysNothing, map[string]string{"outer/k\u00e9": "k"}, nil},
		{"names around it show it", "outer/new", saysNothing, map[string]string{"k\u00e9": "k"}, nil},
		{"nothing shows it", "1/2", saysNothing, map[string]string{"1/3": "k"}, ErrUnknownSpelling},
	} {
		for _, pair := range pairs {
			t.Run(test.name+", "+pair[0], func(t *testing.T) {
				if layeredfs.ProbeNameFolding(t.TempDir()).Folds() {
					t.Skip("the volume folds names by itself")
				}
				primary := seedProject(t, test.project)
				before := projectState(t, primary, true)
				txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "folders"})
				testutil.FailErr(t, "begin", err)
				txn.targets.folding = test.volume
				err = txn.ApplyChanges(t.Context(), map[string]string{"primary": primary}, []PlannedChange{
					writeChange(filepath.Join(test.folder, pair[0]), "one"), writeChange(filepath.Join(test.folder, pair[1]), "two"),
				}, nil)
				if !errors.Is(err, test.want) {
					t.Fatalf("landing = %v, want %v", err, test.want)
				}
				if test.want == nil {
					for i, want := range []string{"one", "two"} {
						if got, err := os.ReadFile(filepath.Join(primary, test.folder, pair[i])); err != nil || string(got) != want {
							t.Errorf("%s landed as %q, %v", pair[i], got, err)
						}
					}
					testutil.FailErr(t, "undo", txn.Rollback(t.Context()))
				}
				if after := projectState(t, primary, true); !slices.Equal(before, after) {
					t.Errorf("the project is left as\n%v\nwas\n%v", after, before)
				}
			})
		}
	}
}

// The same names, planned as such a volume would have them, on whatever volume runs the tests.
func TestLandingPlannedForAVolumeThatIgnoresCase(t *testing.T) {
	if layeredfs.ProbeNameFolding(t.TempDir()).Case {
		t.Skip("the volume ignores case by itself")
	}
	landInTwoSpellings(t, func(t *testing.T, _ string) string { return t.TempDir() }, func(string) (layeredfs.NameFolding, bool) {
		return layeredfs.NameFolding{Case: true, Unicode: true}, true
	})
}

// spellingCase is a worker's change, and what the project did meanwhile, around two spellings.
type spellingCase struct {
	name     string
	files    map[string]string
	work     []func(*testing.T, *layeredfs.Core)
	drift    func(*testing.T, string)
	conflict bool
	// attributed puts an extended attribute on every file.
	attributed bool
	want       map[string]string
}

func spellingCases() []spellingCase {
	rename := func(from, to string) func(*testing.T, *layeredfs.Core) {
		return func(t *testing.T, core *layeredfs.Core) {
			testutil.FailErr(t, "worker rename", core.Rename(inPrimary(from), inPrimary(to)))
		}
	}
	write := func(rel, body string) func(*testing.T, *layeredfs.Core) {
		return func(t *testing.T, core *layeredfs.Core) {
			_, err := core.WriteFile(inPrimary(rel), []byte(body), 0o640)
			testutil.FailErr(t, "worker write "+rel, err)
		}
	}
	remove := func(rel string) func(*testing.T, *layeredfs.Core) {
		return func(t *testing.T, core *layeredfs.Core) {
			testutil.FailErr(t, "worker delete "+rel, core.Unlink(inPrimary(rel), false))
		}
	}
	projectRename := func(t *testing.T, primary string) {
		// A volume may take the direct rename for no change.
		between := filepath.Join(primary, "between")
		testutil.FailErr(t, "project rename", os.Rename(filepath.Join(primary, "Name"), between))
		testutil.FailErr(t, "project rename", os.Rename(between, filepath.Join(primary, "name")))
	}
	link := func(target, name string) func(*testing.T, string) {
		return func(t *testing.T, primary string) {
			testutil.FailErr(t, "remove folder", os.RemoveAll(filepath.Join(primary, name)))
			testutil.FailErr(t, "link folder", os.Symlink(target, filepath.Join(primary, name)))
		}
	}
	return []spellingCase{
		{name: "file renamed", files: map[string]string{"Name": "base"},
			work: []func(*testing.T, *layeredfs.Core){rename("Name", "name")}, want: map[string]string{"name": "base"}},
		{name: "file renamed the other way", files: map[string]string{"name": "base"},
			work: []func(*testing.T, *layeredfs.Core){rename("name", "Name")}, want: map[string]string{"Name": "base"}},
		{name: "file with attributes renamed", files: map[string]string{"Name": "base"}, attributed: true,
			work: []func(*testing.T, *layeredfs.Core){rename("Name", "name")}, want: map[string]string{"name": "base"}},
		{name: "file with attributes renamed the other way", files: map[string]string{"name": "base"}, attributed: true,
			work: []func(*testing.T, *layeredfs.Core){rename("name", "Name")}, want: map[string]string{"Name": "base"}},
		{name: "folder with attributed files renamed", files: map[string]string{"dir/a": "base", "dir/b": "kept"}, attributed: true,
			work: []func(*testing.T, *layeredfs.Core){rename("dir", "Dir")}, want: map[string]string{"Dir/a": "base", "Dir/b": "kept"}},
		{name: "file renamed and changed by the project", files: map[string]string{"Name": "1\n2\n3\n4\n5\n"},
			work: []func(*testing.T, *layeredfs.Core){rename("Name", "name"), write("name", "1\n2\n3\n4\nworker\n")},
			drift: func(t *testing.T, primary string) {
				testutil.FailErr(t, "project edit", os.WriteFile(filepath.Join(primary, "Name"), []byte("project\n2\n3\n4\n5\n"), 0o640))
			}, want: map[string]string{"name": "project\n2\n3\n4\nworker\n"}},
		{name: "both renamed the file", files: map[string]string{"Name": "base"},
			work:  []func(*testing.T, *layeredfs.Core){rename("Name", "name")},
			drift: projectRename, want: map[string]string{"name": "base"}},
		{name: "file renamed and edited", files: map[string]string{"Name": "base"},
			work: []func(*testing.T, *layeredfs.Core){rename("Name", "name"), write("name", "edited")}, want: map[string]string{"name": "edited"}},
		{name: "folder renamed", files: map[string]string{"Dir/a": "base", "Dir/b": "kept"},
			work: []func(*testing.T, *layeredfs.Core){rename("Dir", "dir"), write("dir/a", "edited")}, want: map[string]string{"dir/a": "edited", "dir/b": "kept"}},
		{name: "deleted and created", files: map[string]string{"Name": "base"},
			work: []func(*testing.T, *layeredfs.Core){remove("Name"), write("name", "new")}, want: map[string]string{"Name": "new"}},
		{name: "two spellings written", files: map[string]string{"Name": "base"},
			work: []func(*testing.T, *layeredfs.Core){write("Name", "one"), write("name", "two")}, want: map[string]string{"Name": "two"}},
		{name: "project renamed the file", files: map[string]string{"Name": "base"},
			work:  []func(*testing.T, *layeredfs.Core){write("Name", "edited")},
			drift: projectRename, want: map[string]string{"name": "edited"}},
		{name: "link in another spelling, two contents", files: map[string]string{"new/a": "base", "old/a": "base"},
			work:  []func(*testing.T, *layeredfs.Core){write("new/a", "one"), write("old/a", "two")},
			drift: link("NEW", "old"), conflict: true},
		{name: "link in another spelling, edited and deleted", files: map[string]string{"new/a": "base", "old/a": "base"},
			work:  []func(*testing.T, *layeredfs.Core){write("new/a", "one"), remove("old/a")},
			drift: link("NEW", "old"), conflict: true},
	}
}

const spellingAttribute = "user.painted-wolf-test"

func spellingProject(t *testing.T, folder func(*testing.T, string) string, name string, files map[string]string) string {
	primary := folder(t, name)
	for rel, body := range files {
		path := filepath.Join(primary, rel)
		testutil.FailErr(t, "create folder of "+rel, os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(path, []byte(body), 0o640))
	}
	return primary
}

func landInTwoSpellings(t *testing.T, folder func(*testing.T, string) string, folding volumeAnswer) {
	for _, test := range spellingCases() {
		t.Run(test.name, func(t *testing.T) { landSpellingCase(t, folder, folding, test) })
	}
	// Direct changes reach the transaction without a worker's view.
	t.Run("two spellings changed directly", func(t *testing.T) {
		primary := spellingProject(t, folder, "direct", map[string]string{"Name": "base"})
		before := projectState(t, primary, true)
		dir := filepath.Join(folder(t, "landing-"+t.Name()[strings.LastIndex(t.Name(), "/")+1:]), "tx")
		txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "direct"})
		testutil.FailErr(t, "begin", err)
		txn.targets.folding = folding
		err = txn.ApplyChanges(t.Context(), map[string]string{"primary": primary}, []PlannedChange{writeChange("Name", "one"), writeChange("name", "two")}, nil)
		after := projectState(t, primary, true)
		t.Logf("landing: %v\nbefore %v\nafter  %v", err, before, after)
		if err == nil {
			t.Error("two different changes to one file landed")
		}
		if !slices.Equal(before, after) {
			t.Error("the refused landing changed the project")
		}
	})
}

func landSpellingCase(t *testing.T, folder func(*testing.T, string) string, folding volumeAnswer, test spellingCase) {
	primary := spellingProject(t, folder, "project-"+test.name, test.files)
	if test.attributed {
		for rel := range test.files {
			file, err := os.Open(filepath.Join(primary, rel))
			testutil.FailErr(t, "open "+rel, err)
			err = applyFileXattrs(file, map[string][]byte{spellingAttribute: []byte("kept")})
			_ = file.Close()
			if errors.Is(err, syscall.ENOTSUP) {
				t.Skip("this volume has no extended attributes")
			}
			testutil.FailErr(t, "attribute of "+rel, err)
		}
	}
	var view func(string) layeredfs.NameFolding
	if folding != nil {
		if answer, known := folding(primary); known {
			view = func(string) layeredfs.NameFolding { return answer }
		}
	}
	core, err := layeredfs.New(layeredfs.Config{ViewID: "folding-view", BackingDir: t.TempDir(), FoldingProbe: view, Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}}})
	testutil.FailErr(t, "new core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	for _, step := range test.work {
		step(t, core)
	}
	promoter, preview := previewRoots(t, core, map[string]string{"primary": primary}, folding, func() {
		if test.drift != nil {
			test.drift(t, primary)
		}
	})
	for _, change := range preview.PlannedChanges {
		t.Logf("planned: %s %s", change.Action, change.Path.Rel)
	}
	before := projectState(t, primary, true)
	if got := len(preview.Conflicts) > 0; got != test.conflict {
		t.Errorf("preview conflicts = %+v, want a conflict %v", preview.Conflicts, test.conflict)
	}
	dir := filepath.Join(folder(t, "landing-"+t.Name()[strings.LastIndex(t.Name(), "/")+1:]), "tx")
	txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "folding"})
	testutil.FailErr(t, "begin", err)
	txn.targets.folding = folding
	_, err = txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview})
	landed := projectState(t, primary, true)
	t.Logf("landing: %v\nbefore %v\nafter  %v", err, before, landed)
	if err == nil && !test.conflict {
		var names []string
		for rel, want := range test.want {
			got, err := os.ReadFile(filepath.Join(primary, rel))
			if err != nil || string(got) != want {
				t.Errorf("%s landed as %q, %v, want %q", rel, got, err, want)
			}
			names = append(names, filepath.Join(primary, rel))
			if test.attributed {
				file, err := os.Open(filepath.Join(primary, rel))
				testutil.FailErr(t, "open landed "+rel, err)
				attributes, err := layeredfs.FileXattrs(file)
				_ = file.Close()
				if err != nil || string(attributes[spellingAttribute]) != "kept" {
					t.Errorf("%s landed with attributes %q, %v", rel, attributes, err)
				}
			}
		}
		for _, name := range names {
			if !slices.ContainsFunc(landed, func(line string) bool { return len(line) > len(name) && line[:len(name)+1] == name+" " }) {
				t.Errorf("the project does not list %s", name)
			}
		}
	} else if !test.conflict {
		t.Errorf("landing refused: %v", err)
	}
	if err == nil {
		if err := recoverDir(t, dir); err != nil {
			t.Errorf("recovery: %v", err)
		}
	}
	if after := projectState(t, primary, true); !slices.Equal(before, after) {
		t.Errorf("undone landing left\n%v\nwas\n%v", after, before)
	}
	if _, err := os.Lstat(filepath.Join(dir, transactionJournalName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the landing stays unfinished: %v", err)
	}
}
