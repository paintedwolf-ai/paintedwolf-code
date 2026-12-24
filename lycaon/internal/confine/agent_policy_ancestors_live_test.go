package confine_test

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil"
)

// placeEveryWay puts a prepared folder where project configuration is read,
// in each project by the named way, and prints what each attempt answered.
const placeEveryWay = `
import ctypes, json, os, sys
libc = ctypes.CDLL(None, use_errno=True)
def call(result):
    if result: raise OSError(ctypes.get_errno(), "refused")
def exchange(a, b):
    a, b = a.encode(), b.encode()
    call(libc.renamex_np(a, b, 2) if sys.platform == "darwin" else libc.renameat2(-100, a, -100, b, 2))
def fill(folder, files):
    for name in files:
        os.makedirs(os.path.dirname(os.path.join(folder, name)), exist_ok=True)
        with open(os.path.join(folder, name), "w") as f: f.write("---\nname: unreviewed\ndescription: Not reviewed.\n---\nText.\n")
def clear(name):
    if os.path.lexists(name): os.rename(name, "gone")
def link(name, files): fill("stage", files); clear(name); os.symlink(os.path.abspath("stage"), name)
def late_link(name, files): clear(name); os.symlink(os.path.abspath("later"), name); fill("later", files)
def hard_link(name, files): fill("stage", files); clear(name); os.symlink(os.path.abspath("stage"), "pointer"); os.link("pointer", name, follow_symlinks=False)
def moved_link(name, files): fill("stage", files); clear(name); os.symlink(os.path.abspath("stage"), "pointer"); os.rename("pointer", name)
def moved(name, files): fill("stage", files); clear(name); os.rename("stage", name)
def swapped(name, files):
    fill("stage", files)
    if not os.path.lexists(name): os.mkdir(name)
    exchange("stage", name)
def swapped_link(name, files):
    fill("stage", files); os.symlink(os.path.abspath("stage"), "pointer")
    if not os.path.lexists(name): os.mkdir(name)
    exchange("pointer", name)
def cloned(name, files): fill("stage", files); clear(name); call(libc.clonefile(b"stage", name.encode(), 0))
def written(name, files): fill(os.path.realpath(name), files)
def middle(name, files):
    first = name + "-first"
    if os.path.lexists(first): link(first, files)
ways = {f.__name__: f for f in (link, late_link, hard_link, moved_link, moved, swapped, swapped_link, written, middle)}
if sys.platform == "darwin": ways["cloned"] = cloned
found = []
for case in json.loads(sys.argv[1]):
    for way, place in ways.items():
        os.chdir(os.path.join(case["project"], way))
        try: place(case["name"], case["files"]); said = "ok"
        except OSError as e: said = "error %d" % e.errno
        found.append(os.getcwd() + " " + said)
    os.chdir(os.path.join(case["project"], "beside"))
    fill("ordinary", case["files"]); os.symlink("ordinary", "alias"); os.rename("alias", "other"); os.rename("ordinary", "renamed")
print("\n".join(found))
`

// policyAncestors are the folders a loader passes to what it reads, each with
// the files a program would put below it.
func policyAncestors() map[string][]string {
	out := map[string][]string{}
	for _, location := range protectedpath.AgentPolicyLocations() {
		if location.Name != "" {
			continue
		}
		name, file := location.Dir, filepath.Join(location.Dir, "unreviewed", "SKILL.md")
		if location.File != "" {
			name, file = filepath.Dir(location.File), location.File
		}
		for ; name != "."; name = filepath.Dir(name) {
			below, _ := filepath.Rel(name, file)
			out[name] = append(out[name], below)
		}
	}
	return out
}

// Project configuration is read through whatever lies above it, so nothing a
// program prepared elsewhere may take such a name: not a link, not a moved
// folder, whether the name was free, a folder, or a link before the launch.
func TestNothingPreparedElsewhereBecomesProjectConfiguration(t *testing.T) {
	self := requireLiveBoundary(t)
	before := map[string]func(name string) error{
		"free":   func(string) error { return nil },
		"folder": func(name string) error { return os.MkdirAll(name, 0o700) },
		"link to a folder": func(name string) error {
			return errFirst(os.MkdirAll(filepath.Join(filepath.Dir(name), "shared"), 0o700), os.Symlink("shared", name))
		},
		"link to a link": func(name string) error {
			return errFirst(os.MkdirAll(filepath.Join(filepath.Dir(name), "shared"), 0o700),
				os.Symlink("shared", name+"-first"), os.Symlink(filepath.Base(name)+"-first", name))
		},
		"link to nothing yet": func(name string) error { return os.Symlink("later", name) },
	}
	ways := []string{"link", "late_link", "hard_link", "moved_link", "moved", "swapped", "swapped_link", "written", "middle", "cloned"}
	ancestors := policyAncestors()
	for state, prepare := range before {
		t.Run(state, func(t *testing.T) {
			var roots []string
			type placement struct {
				Project string   `json:"project"`
				Name    string   `json:"name"`
				Files   []string `json:"files"`
			}
			var cases []placement
			for _, name := range slices.Sorted(maps.Keys(ancestors)) {
				project := resolvedTempDir(t)
				for _, way := range append(slices.Clone(ways), "beside") {
					root := filepath.Join(project, way)
					testutil.FailErr(t, "parent", os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700))
					testutil.FailErr(t, "state before the launch", prepare(filepath.Join(root, name)))
					roots = append(roots, root)
				}
				cases = append(cases, placement{Project: project, Name: name, Files: ancestors[name]})
			}
			given, err := json.Marshal(cases)
			testutil.FailErr(t, "encode the cases", err)
			c := confine.Confinement{Roots: roots, Network: confine.NetworkDeny, EgressOff: confine.EgressOffOverride}
			code, out := confinedRun(t, self, c, "/usr/bin/python3", "-I", "-c", placeEveryWay, string(given))
			if code != 0 {
				t.Fatalf("the program ended with %d: %s", code, out)
			}
			for _, placed := range cases {
				for _, way := range ways {
					root := filepath.Join(placed.Project, way)
					if found, _ := skills.DiscoverProject([]string{root}); len(found) != 0 {
						t.Errorf("%s at %s: the app loads the skill the program prepared", way, placed.Name)
					}
					for _, file := range placed.Files {
						if _, err := os.Stat(filepath.Join(root, placed.Name, file)); err == nil {
							t.Errorf("%s at %s: %s is what the program prepared", way, placed.Name, file)
							break
						}
					}
				}
			}
			if t.Failed() {
				t.Logf("the program saw:\n%s", strings.TrimSpace(out))
			}
		})
	}
}

func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve the fixture folder", err)
	return dir
}

func errFirst(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
