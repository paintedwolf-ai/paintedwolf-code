package privategit

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func viewFiles(t *testing.T, core *layeredfs.Core, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	var walk func(rel string)
	walk = func(rel string) {
		entries, err := core.ReadDir(layeredfs.QualifiedPath{RootID: "primary", Rel: rel})
		testutil.FailErr(t, "list "+rel, err)
		for _, entry := range entries {
			name := rel + "/" + entry.Name
			if entry.Kind == layeredfs.EntryDirectory {
				walk(name)
				continue
			}
			content, err := core.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: name})
			testutil.FailErr(t, "read "+name, err)
			inside, err := filepath.Rel(dir, name)
			testutil.FailErr(t, "name", err)
			files[filepath.ToSlash(inside)] = string(content)
		}
	}
	walk(dir)
	return files
}

// A folder can hold a repository of its own. Moving the folder, or one above it, either takes the
// repository along or is refused as between two devices; it never loses a file of it.
func TestRenamingAFolderKeepsTheRepositoryInIt(t *testing.T) {
	for name, tc := range map[string]struct {
		repo, from, to string
		touch          bool
	}{
		"the repository's folder": {"lib", "lib", "moved", true},
		"a folder above it":       {"libs/one", "libs", "moved", true},
		"untouched repository":    {"lib", "lib", "moved", false},
	} {
		t.Run(name, func(t *testing.T) {
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve", err)
			trunk := filepath.Join(tmp, "trunk")
			nested := filepath.Join(trunk, filepath.FromSlash(tc.repo))
			testutil.FailErr(t, "mkdir", os.MkdirAll(nested, 0o755))
			testutil.FailErr(t, "write", os.WriteFile(filepath.Join(nested, "file"), []byte("nested\n"), 0o644))
			gittest.InitCommit(t, nested, "nested")
			testutil.FailErr(t, "write", os.WriteFile(filepath.Join(trunk, "file"), []byte("trunk\n"), 0o644))
			testutil.FailErr(t, "ignore", os.WriteFile(filepath.Join(trunk, ".gitignore"), []byte("lib\nlibs\nmoved\n"), 0o644))
			gittest.InitCommit(t, trunk, "initial")

			mgr := newTestManager(t, tmp)
			core := newMountedViewWithManager(t, mgr, "view-rename", trunk)
			at := func(rel string) layeredfs.QualifiedPath {
				return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
			}
			var before map[string]string
			if tc.touch {
				_, err = core.WriteFile(at(tc.repo+"/.git/description"), []byte("the worker's own"), 0o644)
				testutil.FailErr(t, "write into the repository", err)
				_, err = core.WriteFile(at(tc.repo+"/.git/ro-trunc"), []byte("read-only\n"), 0o444)
				testutil.FailErr(t, "write read-only file for truncate", err)
				_, err = core.WriteFile(at(tc.repo+"/.git/ro-write"), []byte("read-only\n"), 0o444)
				testutil.FailErr(t, "write read-only file for write", err)
				before = viewFiles(t, core, tc.from)
			}

			folder := tc.to
			switch err := core.Rename(at(tc.from), at(tc.to)); {
			case errors.Is(err, syscall.EXDEV):
				folder = tc.from
			case err != nil:
				t.Fatalf("rename: %v", err)
			}
			for range 2 {
				_, finish, _, err := PrepareManagerViewOperation(gitexec.AgentEntry(t.Context()), mgr, trunk, "worker-view-rename")
				testutil.FailErr(t, "prepare next command", err)
				testutil.FailErr(t, "finish next command", finish())
				after := viewFiles(t, core, folder)
				if before == nil {
					if after[".git/HEAD"] == "" || after["file"] != "nested\n" {
						t.Fatalf("in %s, untouched repository missing expected files: %v", folder, slices.Sorted(maps.Keys(after)))
					}
					before = after
					continue
				}
				if !reflect.DeepEqual(after, before) {
					lost := slices.DeleteFunc(slices.Sorted(maps.Keys(before)), func(file string) bool { return after[file] == before[file] })
					t.Fatalf("in %s, lost or changed: %v", folder, lost)
				}
			}
			if folder == tc.to && tc.touch {
				// Taken-over 0o444 repository files must remain both truncatable and writable.
				movedRepo := tc.to
				if rel, err := filepath.Rel(tc.from, tc.repo); err == nil && rel != "." {
					movedRepo = tc.to + "/" + filepath.ToSlash(rel)
				}
				_, err = core.SetAttr(at(movedRepo+"/.git/ro-trunc"), layeredfs.SetAttrRequest{Size: new(int64(0))})
				testutil.FailErr(t, "truncate taken-over read-only file", err)
				_, err = core.WriteFile(at(movedRepo+"/.git/ro-write"), []byte("rewritten\n"), 0o644)
				testutil.FailErr(t, "write taken-over read-only file", err)
				got, err := core.ReadFile(at(movedRepo + "/.git/ro-write"))
				testutil.FailErr(t, "read rewritten file", err)
				if string(got) != "rewritten\n" {
					t.Fatalf("rewritten file = %q, want %q", got, "rewritten\n")
				}
			}
		})
	}
}
