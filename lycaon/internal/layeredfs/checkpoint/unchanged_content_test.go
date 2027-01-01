package checkpoint

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Whoever did not change a file's content never causes a conflict over it and never undoes the other
// side's change, whatever the file holds and whoever's version is chosen. What that side did change
// about the file lands with it.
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
	for kind, content := range kinds {
		for does, worker := range workers {
			projects := []string{"1", "3", ""}
			if worker.version != "1" {
				projects = []string{"1"}
			}
			for _, project := range projects {
				choices := []bool{false}
				if project != "" {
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
							if project == "" {
								testutil.FailErr(t, "project deletes", os.Remove(file))
							} else {
								testutil.FailErr(t, "project edit", os.WriteFile(file, content(project), 0o640))
							}
						})
						if chosen {
							choices := map[layeredfs.QualifiedPath]ConflictResolution{inPrimary("f"): {Choice: ResolutionApplyWorker}}
							preview, err = promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "cp-linked", Resolutions: choices})
							testutil.FailErr(t, "preview the choice", err)
						}
						if project == "" && worker.mode != 0o640 {
							if len(preview.Conflicts) != 1 || preview.Conflicts[0].Cause != CauseProjectDeleted {
								t.Fatalf("conflicts = %+v, want the deletion against the worker's change", preview.Conflicts)
							}
							return
						}
						if len(preview.Conflicts) != 0 {
							t.Fatalf("conflicts = %+v, want none", preview.Conflicts)
						}
						_, err = promoteAndCommit(t, promoter, ApplyRequest{Preview: preview})
						testutil.FailErr(t, "land", err)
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
