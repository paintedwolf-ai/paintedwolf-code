//go:build darwin || linux

package confine

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The host works outside the sandbox, so whatever a program puts in the way of
// a refused folder, the host creates that one name in the folder the action
// began with, or nothing at all.
func TestHostMakesOnlyTheRefusedFolderWhereTheActionBegan(t *testing.T) {
	names := map[string]bool{}
	for _, location := range protectedpath.AgentPolicyLocations() {
		if location.Name == "" {
			names[filepath.Dir(location.Dir+location.File)] = true
		}
	}
	// Each state is put in place after the action began.
	meanwhile := map[string]func(name, elsewhere string) error{
		"nothing":           func(string, string) error { return nil },
		"link to a folder":  func(name, elsewhere string) error { return os.Symlink(elsewhere, name) },
		"link to a new one": func(name, elsewhere string) error { return os.Symlink(filepath.Join(elsewhere, "new"), name) },
		"file":              func(name, _ string) error { return os.WriteFile(name, []byte("kept"), 0o600) },
		"folder":            func(name, _ string) error { return os.MkdirAll(filepath.Join(name, "kept"), 0o700) },
		"nothing above":     func(name, _ string) error { return os.Rename(filepath.Dir(name), filepath.Dir(name)+"-away") },
		"other folder above": func(name, _ string) error {
			return errors.Join(os.Rename(filepath.Dir(name), filepath.Dir(name)+"-away"), os.Mkdir(filepath.Dir(name), 0o700))
		},
		"link above": func(name, elsewhere string) error {
			return errors.Join(os.Rename(filepath.Dir(name), filepath.Dir(name)+"-away"), os.Symlink(elsewhere, filepath.Dir(name)))
		},
	}
	reports := map[string]func(name string) kernelRefusal{
		"new folder": func(name string) kernelRefusal {
			return kernelRefusal{Operation: fileWriteCreateOperation, Target: name, CreatesDirectory: true, Count: 1}
		},
		"new file": func(name string) kernelRefusal {
			return kernelRefusal{Operation: fileWriteCreateOperation, Target: name, Count: 1}
		},
		"removal": func(name string) kernelRefusal {
			return kernelRefusal{Operation: "file-write-unlink", Target: name, CreatesDirectory: true, Count: 1}
		},
		"shortened name": func(name string) kernelRefusal {
			return kernelRefusal{Operation: fileWriteCreateOperation, Target: name, CreatesDirectory: true, Truncated: true, Count: 1}
		},
		"neighbour": func(name string) kernelRefusal {
			return kernelRefusal{Operation: fileWriteCreateOperation, Target: name + "-other", CreatesDirectory: true, Count: 1}
		},
	}
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	for name := range names {
		for state, put := range meanwhile {
			for kind, report := range reports {
				t.Run(name+"/"+state+"/"+kind, func(t *testing.T) {
					base, err := filepath.EvalSymlinks(t.TempDir())
					testutil.FailErr(t, "resolve the test folder", err)
					project, elsewhere := filepath.Join(base, "project"), filepath.Join(base, "elsewhere")
					full := filepath.Join(project, name)
					testutil.FailErr(t, "project", os.MkdirAll(filepath.Dir(full), 0o700))
					testutil.FailErr(t, "another folder", os.Mkdir(elsewhere, 0o700))
					rules, err := filesystemRules(Confinement{Roots: []string{project}})
					testutil.FailErr(t, "rules", err)
					feed := &refusalFeed{rules: rules, folders: projectFoldersOf(rules), keys: map[refusalIdentity]int{}}
					testutil.FailErr(t, "state", put(full, elsewhere))
					before := entriesBelow(t, base)
					feed.record(report(full))
					want := maps.Clone(before)
					made := state == "nothing" && kind == "new folder"
					if made {
						want[filepath.Join("project", name)] = fs.ModeDir
					}
					if after := entriesBelow(t, base); !maps.Equal(after, want) {
						t.Fatalf("entries after the refusal: %v, want %v", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(want)))
					}
					if got := feed.snapshot().Refusals[0].ProjectFolder == ProjectFolderMade; got != made {
						t.Fatalf("the refusal reports a created folder: %v, want %v", got, made)
					}
				})
			}
		}
	}
}

func entriesBelow(t *testing.T, root string) map[string]fs.FileMode {
	t.Helper()
	out := map[string]fs.FileMode{}
	testutil.FailErr(t, "list entries", filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		out[rel] = entry.Type()
		return err
	}))
	return out
}
