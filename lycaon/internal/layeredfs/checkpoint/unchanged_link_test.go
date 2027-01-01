package checkpoint

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Where a link leads is its content. A worker that did not change it never undoes what the project
// did to the link, whoever's version is chosen, and is asked about only where both changed the link.
func TestUnchangedLinkTargetStaysTheProjects(t *testing.T) {
	folds := func(string) (layeredfs.NameFolding, bool) {
		return layeredfs.NameFolding{Case: true, Unicode: true}, true
	}
	const project, file = "-> project", "a file"
	remake := func(target string) func(*testing.T, *layeredfs.Core) {
		return func(t *testing.T, core *layeredfs.Core) {
			testutil.FailErr(t, "worker removes link", core.Unlink(inPrimary("Name"), false))
			_, err := core.Symlink(target, inPrimary("Name"))
			testutil.FailErr(t, "worker links", err)
		}
	}
	for _, test := range []struct {
		name, landsAs string
		work          func(*testing.T, *layeredfs.Core)
		// lands is what the place holds afterwards, by what the project has there, and no entry is a question.
		lands, chosen map[string]string
	}{
		{"makes the same link again", "Name", remake("base"),
			map[string]string{"-> base": "-> base", project: project, "": "", file: file},
			map[string]string{"-> base": "-> base", project: project}},
		{"changes only the spelling", "name", func(t *testing.T, core *layeredfs.Core) {
			testutil.FailErr(t, "worker rename", core.Rename(inPrimary("Name"), inPrimary("name")))
		},
			map[string]string{"-> base": "-> base", project: project},
			map[string]string{"-> base": "-> base", project: project, "": "-> base", file: "-> base"}},
		{"changes the target", "Name", remake("worker"),
			map[string]string{"-> base": "-> worker"},
			map[string]string{"-> base": "-> worker", project: "-> worker", "": "-> worker", file: "-> worker"}},
	} {
		for _, has := range []string{"-> base", project, "", file} {
			t.Run(test.name+"/project has "+has, func(t *testing.T) {
				primary := seedProject(t, map[string]string{"Name": "-> base"})
				place := filepath.Join(primary, "Name")
				core, err := layeredfs.New(layeredfs.Config{ViewID: "view", BackingDir: t.TempDir(),
					FoldingProbe: func(string) layeredfs.NameFolding { answer, _ := folds(""); return answer },
					Roots:        []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}}})
				testutil.FailErr(t, "new core", err)
				t.Cleanup(func() { _ = core.ReleaseView() })
				test.work(t, core)
				promoter, preview := previewRoots(t, core, map[string]string{"primary": primary}, folds, func() {
					testutil.FailErr(t, "project removes link", os.Remove(place))
					if target, link := cutLink(has); link {
						testutil.FailErr(t, "project links", os.Symlink(target, place))
					} else if has != "" {
						testutil.FailErr(t, "project writes", os.WriteFile(place, []byte(has), 0o640))
					}
				})
				before := projectState(t, primary, false)
				land := func(preview *PromotionPreview, want string, lands bool) {
					t.Helper()
					if !lands {
						if len(preview.Conflicts) == 0 {
							t.Errorf("both changed the link and nothing is asked")
						}
						return
					}
					if len(preview.Conflicts) > 0 {
						t.Errorf("conflicts = %+v, want none", preview.Conflicts)
						return
					}
					txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "link"})
					testutil.FailErr(t, "begin", err)
					txn.targets.folding = folds
					_, err = txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview})
					testutil.FailErr(t, "land", err)
					names, err := os.ReadDir(primary)
					testutil.FailErr(t, "list project", err)
					got := ""
					if len(names) == 1 && names[0].Name() == test.landsAs {
						if target, err := os.Readlink(filepath.Join(primary, test.landsAs)); err == nil {
							got = "-> " + target
						} else {
							body, err := os.ReadFile(filepath.Join(primary, test.landsAs))
							testutil.FailErr(t, "read project", err)
							got = string(body)
						}
					}
					if got != want || (want == "") != (len(names) == 0) {
						t.Errorf("the project has %v with %q, want %q", names, got, want)
					}
					testutil.FailErr(t, "undo", txn.Rollback(t.Context()))
					if after := projectState(t, primary, false); !slices.Equal(before, after) {
						t.Errorf("undone landing left\n%v\nwas\n%v", after, before)
					}
				}
				want, lands := test.lands[has]
				land(preview, want, lands)
				if want, offered := test.chosen[has]; offered {
					chosen, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "cp-linked",
						Resolutions: map[layeredfs.QualifiedPath]ConflictResolution{inPrimary(test.landsAs): {Choice: ResolutionApplyWorker}}})
					testutil.FailErr(t, "preview the choice", err)
					land(chosen, want, true)
				}
			})
		}
	}
}
