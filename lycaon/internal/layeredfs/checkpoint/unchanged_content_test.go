package checkpoint

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Whoever did not change a file's content never causes a conflict over it and never undoes the other
// side's change, whatever the file holds and whoever's version is chosen. What that side did change
// about the file lands with it. Where the project has a folder or a link by then, a file that the
// worker left as it was takes nothing away.
func TestUnchangedContentNeverConflicts(t *testing.T) {
	kinds := map[string]func(version string) []byte{
		"text":     func(version string) []byte { return []byte("version " + version + "\n") },
		"not text": func(version string) []byte { return []byte("\x89PNG\x00\n" + version + "\n\xff") },
		"large": func(version string) []byte {
			return bytes.Repeat([]byte("\x00film "+version+"\n"), MaxMergeBytes/8)
		},
	}
	workers := map[string]struct {
		edit    func(t *testing.T, core *layeredfs.Core, content func(string) []byte)
		version string
		mode    fs.FileMode
		linked  bool
	}{
		"writes the same again": {version: "1", mode: 0o640, edit: func(t *testing.T, core *layeredfs.Core, content func(string) []byte) {
			_, err := core.WriteFile(inPrimary("f"), content("1"), 0o640)
			testutil.FailErr(t, "write the same", err)
		}},
		"changes the mode": {version: "1", mode: 0o600, edit: func(t *testing.T, core *layeredfs.Core, _ func(string) []byte) {
			_, err := core.SetAttr(inPrimary("f"), layeredfs.SetAttrRequest{Mode: new(fs.FileMode(0o600))})
			testutil.FailErr(t, "change mode", err)
		}},
		"links a second name": {version: "1", mode: 0o640, linked: true, edit: func(t *testing.T, core *layeredfs.Core, _ func(string) []byte) {
			_, err := core.Link(inPrimary("f"), inPrimary("g"))
			testutil.FailErr(t, "link", err)
		}},
		"changes the content": {version: "2", mode: 0o640, edit: func(t *testing.T, core *layeredfs.Core, content func(string) []byte) {
			_, err := core.WriteFile(inPrimary("f"), content("2"), 0o640)
			testutil.FailErr(t, "write", err)
		}},
	}
	elsewhere := map[string]func(t *testing.T, file string){
		"folder": func(t *testing.T, file string) {
			testutil.FailErr(t, "project makes a folder", os.Mkdir(file, 0o755))
			testutil.FailErr(t, "project fills it", os.WriteFile(filepath.Join(file, "kept"), []byte("the project's work"), 0o640))
		},
		"link": func(t *testing.T, file string) {
			testutil.FailErr(t, "project links", os.Symlink("elsewhere", file))
		},
	}
	for kind, content := range kinds {
		for does, worker := range workers {
			projects := []string{"1", "3", "", "folder", "link"}
			if worker.version != "1" {
				projects = []string{"1"}
			}
			for _, project := range projects {
				choices := []bool{false}
				if project != "" && elsewhere[project] == nil {
					choices = append(choices, true)
				}
				for _, chosen := range choices {
					t.Run(kind+"/"+does+"/project "+project+map[bool]string{true: "/worker chosen"}[chosen], func(t *testing.T) {
						primary := seedProject(t, map[string]string{"f": string(content("1"))})
						file := filepath.Join(primary, "f")
						core, err := layeredfs.New(layeredfs.Config{ViewID: "view", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}}})
						testutil.FailErr(t, "new core", err)
						t.Cleanup(func() { _ = core.ReleaseView() })
						worker.edit(t, core, content)
						promoter, preview := previewView(t, core, primary, func() {
							if replace := elsewhere[project]; project == "" || replace != nil {
								testutil.FailErr(t, "project deletes", os.Remove(file))
								if replace != nil {
									replace(t, file)
								}
							} else {
								testutil.FailErr(t, "project edit", os.WriteFile(file, content(project), 0o640))
							}
						})
						if chosen {
							choices := map[layeredfs.QualifiedPath]ConflictResolution{inPrimary("f"): {Choice: ResolutionApplyWorker}}
							preview, err = promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "cp-linked", Resolutions: choices})
							testutil.FailErr(t, "preview the choice", err)
						}
						if (project == "" || elsewhere[project] != nil) && worker.mode != 0o640 {
							cause := CauseProjectDeleted
							if project != "" {
								cause = CauseProjectNotFile
							}
							if len(preview.Conflicts) != 1 || preview.Conflicts[0].Cause != cause {
								t.Fatalf("conflicts = %+v, want the project's change against the worker's", preview.Conflicts)
							}
							return
						}
						before := projectState(t, primary, true)
						if len(preview.Conflicts) != 0 {
							t.Fatalf("conflicts = %+v, want none", preview.Conflicts)
						}
						_, err = promoteAndCommit(t, promoter, ApplyRequest{Preview: preview})
						testutil.FailErr(t, "land", err)
						if elsewhere[project] != nil {
							after := projectState(t, primary, true)
							for _, line := range before[1:] {
								if !slices.Contains(after, line) {
									t.Errorf("the project no longer has %s, but\n%v", line, after)
								}
							}
							return
						}
						got, err := os.ReadFile(file)
						if project == "" {
							if !os.IsNotExist(err) {
								t.Fatalf("the deleted file came back: %v", err)
							}
							return
						}
						testutil.FailErr(t, "read project", err)
						want := project
						if project == "1" {
							want = worker.version
						}
						if !bytes.Equal(got, content(want)) {
							t.Fatalf("the project holds other content than version %s", want)
						}
						info, err := os.Stat(file)
						testutil.FailErr(t, "stat", err)
						if info.Mode().Perm() != worker.mode {
							t.Errorf("mode = %v, want %v", info.Mode().Perm(), worker.mode)
						}
						if worker.linked {
							second, err := os.Stat(filepath.Join(primary, "g"))
							testutil.FailErr(t, "stat second name", err)
							if !os.SameFile(info, second) {
								t.Error("the two names are two files")
							}
						}
					})
				}
			}
		}
	}
}
