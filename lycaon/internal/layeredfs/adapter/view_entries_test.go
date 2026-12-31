package adapter_test

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A worker sees the same project files whether its view is mounted or copied: every folder a person
// keeps, whatever its name, and none of the engine storage the request hides.
func TestMountedAndCopiedViewsShowTheSameEntries(t *testing.T) {
	const hiddenName = ".engine-placement"
	project := t.TempDir()
	want := []string{
		".lycaon/notes.txt",
		"a.txt",
		"pkg/.lycaon/nested.txt",
		settingsoverlay.Rel(settingsoverlay.WorkflowsDirName, "own.yaml"),
	}
	slices.Sort(want)
	for _, rel := range append([]string{"state/store.db", "pkg/" + hiddenName + "/x.txt"}, want...) {
		file := filepath.Join(project, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(file), 0o755))
		testutil.FailErr(t, "seed "+rel, os.WriteFile(file, []byte(rel), 0o644))
	}

	copied := adapter.NewEagerCopyAdapter()
	for _, view := range []struct {
		name     string
		adapter  adapter.Adapter
		dirClone adapter.DirectoryCloner
	}{
		{"mounted", adaptertest.NewMounted(adaptertest.MountedConfig{AdapterID: adapter.AdapterFUSELinux, TargetOS: "linux"}), nil},
		{"copied", copied, nil},
		{"copied_entry_by_entry", copied, func(string, string) (bool, error) { return false, nil }},
	} {
		t.Run(view.name, func(t *testing.T) {
			tmp := t.TempDir()
			prepared, err := view.adapter.Prepare(t.Context(), adapter.PrepareRequest{
				ViewID: "view-" + view.name, BackingDir: filepath.Join(tmp, "backing"), RuntimeDir: filepath.Join(tmp, "runtime"),
				Grants:         []adapter.RootGrant{{RootID: "main", Label: "main", SourcePath: project, IsPrimary: true}},
				HiddenPaths:    []string{filepath.Join(project, "state")},
				HiddenNames:    []string{hiddenName},
				CloneDirectory: view.dirClone,
			})
			testutil.FailErr(t, "Prepare", err)
			t.Cleanup(func() { _, _ = view.adapter.Release(context.Background(), prepared.ViewID) })

			got := viewFiles(t, prepared.Core, ".")
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("view shows %v, want %v", got, want)
			}
		})
	}
}

func viewFiles(t *testing.T, core *layeredfs.Core, dir string) []string {
	t.Helper()
	entries, err := core.ReadDir(layeredfs.QualifiedPath{RootID: "main", Rel: dir})
	testutil.FailErr(t, "list "+dir, err)
	var files []string
	for _, entry := range entries {
		rel := path.Join(dir, entry.Name)
		if entry.Kind == layeredfs.EntryDirectory {
			files = append(files, viewFiles(t, core, rel)...)
			continue
		}
		files = append(files, rel)
	}
	return files
}
