//go:build unix

package confine

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestParseChildLimit(t *testing.T) {
	for report, want := range map[string]uint64{"256\n": 256, "unlimited\n": math.MaxUint64} {
		if got, err := parseChildLimit(report); err != nil || got != want {
			t.Errorf("%q = %d, %v; want %d", report, got, err, want)
		}
	}
	for _, report := range []string{"", "many\n", "-1\n", "256\n256\n"} {
		if got, err := parseChildLimit(report); err == nil {
			t.Errorf("%q accepted as %d", report, got)
		}
	}
}

func TestChildDescriptorLimitReportsAFailedMeasurement(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if limit, err := ChildResourceLimit(ctx, "nofile"); err == nil {
		t.Fatalf("a canceled measurement reported %+v", limit)
	}
}

func TestApplyProcessAttributesRefusesAnUnknownResource(t *testing.T) {
	if err := applyProcessAttributes(ProcessAttributes{Limits: []ResourceLimit{{Resource: "unknown"}}}); err == nil {
		t.Fatal("an unknown resource was applied")
	}
}

// The host works outside the sandbox, so whatever a program puts in the way of
// a refused folder, the host creates only the missing names, in the folder the
// action began with, or nothing at all.
func TestHostMakesOnlyMissingFoldersWhereTheActionBegan(t *testing.T) {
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
		"link beside": func(name, elsewhere string) error {
			for beside := range names {
				if beside != filepath.Base(name) {
					return os.Symlink(elsewhere, filepath.Join(filepath.Dir(name), beside))
				}
			}
			return nil
		},
		"nothing above": func(name, _ string) error { return os.Rename(filepath.Dir(name), filepath.Dir(name)+"-away") },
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
					made := (state == "nothing" || state == "link beside") && kind == "new folder"
					if made {
						for beside := range names {
							if _, there := before[filepath.Join("project", beside)]; !there && filepath.Dir(beside) == filepath.Dir(name) {
								want[filepath.Join("project", beside)] = fs.ModeDir
							}
						}
					}
					if after := entriesBelow(t, base); !maps.Equal(after, want) {
						t.Fatalf("entries after the refusal: %v, want %v", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(want)))
					}
					answer := feed.snapshot().Refusals[0].ProjectFolder
					if got := answer != nil && len(answer.Made) > 0; got != made {
						t.Fatalf("the refusal reports created folders: %+v, want %v", answer, made)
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

// Only a repository that has a commit and was never checked out is an
// unfinished clone, and nothing a program puts there holds the host up.
func TestUnfinishedCloneIsReadFromTheRepository(t *testing.T) {
	const commit = "0123456789012345678901234567890123456789\n"
	file := func(body string) func(string) error {
		return func(path string) error {
			return errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(body), 0o600))
		}
	}
	pipe := func(path string) error {
		return errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), unix.Mkfifo(path, 0o600))
	}
	for name, tc := range map[string]struct {
		entries  map[string]func(string) error
		worktree map[string]func(string) error
		made     []string
		want     bool
	}{
		"no repository": {want: false},
		"clone": {
			entries: map[string]func(string) error{"HEAD": file("ref: refs/heads/main\n"), "refs/heads/main": file(commit)},
			want:    true,
		},
		"clone of a tag": {
			entries: map[string]func(string) error{"HEAD": file(commit)},
			want:    true,
		},
		"fresh clone with empty host-created folder": {
			entries:  map[string]func(string) error{"HEAD": file("ref: refs/heads/main\n"), "refs/heads/main": file(commit)},
			worktree: map[string]func(string) error{".agents": func(path string) error { return os.MkdirAll(path, 0o755) }},
			made:     []string{".agents"},
			want:     true,
		},
		"populated repo without index preserves user edits": {
			entries:  map[string]func(string) error{"HEAD": file("ref: refs/heads/main\n"), "refs/heads/main": file(commit)},
			worktree: map[string]func(string) error{"notes.txt": file("uncommitted user edits\n")},
			want:     false,
		},
		"non-empty project folder is not an empty clone": {
			entries:  map[string]func(string) error{"HEAD": file("ref: refs/heads/main\n"), "refs/heads/main": file(commit)},
			worktree: map[string]func(string) error{".agents/local.md": file("local skill\n")},
			made:     []string{".agents"},
			want:     false,
		},
		"new repository": {
			entries: map[string]func(string) error{"HEAD": file("ref: refs/heads/main\n")},
			want:    false,
		},
		"checked out": {
			entries: map[string]func(string) error{"HEAD": file(commit), "index": file("DIRC")},
			want:    false,
		},
		"ref outside": {
			entries: map[string]func(string) error{"HEAD": file("ref: ../../outside\n")},
			want:    false,
		},
		"pipe for HEAD": {
			entries: map[string]func(string) error{"HEAD": pipe},
			want:    false,
		},
		"pipe for the ref": {
			entries: map[string]func(string) error{"HEAD": file("ref: refs/heads/main\n"), "refs/heads/main": pipe},
			want:    false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "file beside the project", os.WriteFile(filepath.Join(filepath.Dir(root), "outside"), []byte(commit), 0o600))
			for entry, put := range tc.entries {
				testutil.FailErr(t, entry, put(filepath.Join(root, ".git", entry)))
			}
			for entry, put := range tc.worktree {
				testutil.FailErr(t, entry, put(filepath.Join(root, entry)))
			}
			made := make([]string, 0, len(tc.made))
			for _, rel := range tc.made {
				made = append(made, filepath.Join(root, rel))
			}
			if got := neverCheckedOut(root, made); got != tc.want {
				t.Fatalf("unfinished clone = %v, want %v", got, tc.want)
			}
		})
	}
}
