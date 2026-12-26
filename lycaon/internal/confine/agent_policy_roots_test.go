package confine_test

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil"
)

// registeredLongRoots registers count project roots whose paths are each
// several hundred bytes, the shape that once folded into one oversized regex.
func registeredLongRoots(t *testing.T, count int) []string {
	t.Helper()
	base := t.TempDir()
	roots := make([]string, 0, count)
	for i := range count {
		root := filepath.Join(base, strings.Repeat("registered-project-", 10)+string(rune('a'+i)), "checkout")
		testutil.FailErr(t, "create registered root", os.MkdirAll(root, 0o700))
		roots = append(roots, fspath.CanonicalPath(root))
	}
	confine.SetAgentPolicyRootsSource(func() []string { return roots })
	t.Cleanup(func() { confine.SetAgentPolicyRootsSource(nil) })
	return roots
}

// packageExecutionConfinement mirrors the read floor a package execution adds:
// the catalog's protected read roots plus protected files found in the project.
func packageExecutionConfinement(t *testing.T, project string) confine.Confinement {
	t.Helper()
	catalog, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load sensitive paths", err)
	envFile := filepath.Join(project, ".env")
	writeFixtureFile(t, envFile)
	reads := catalog.ProtectedPathRoots(sensitivepath.ModeRead)
	if match, ok := catalog.Match(envFile, sensitivepath.ModeRead); ok && match.Protected {
		reads = append(reads, envFile)
	}
	return confine.Confinement{Roots: []string{project}, ReadDenyPaths: reads, Network: confine.NetworkDeny}
}

func TestAgentPolicyFloorCoversEveryRegisteredRootWithReadableFilters(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	roots := registeredLongRoots(t, 8)
	project := t.TempDir()
	c := packageExecutionConfinement(t, project)
	_, err := confine.BuildSeatbeltProfile(c)
	testutil.FailErr(t, "BuildSeatbeltProfile", err)
	boundary := confine.BoundaryOf(&c)
	if !boundary.Applied {
		t.Fatal("package-execution confinement did not project an applied boundary")
	}
	for _, root := range append(roots, fspath.CanonicalPath(project)) {
		for _, path := range []string{filepath.Join(root, "AGENTS.md"), filepath.Join(root, "pkg", "agents.MD")} {
			if got := boundary.Filesystem.Verdict(confine.AccessWrite, path); got.Allowed || got.Layer != confine.FloorAgentPolicy {
				t.Fatalf("write %s = %+v, want the agent-policy floor", path, got)
			}
		}
	}
	if got := boundary.Filesystem.Verdict(confine.AccessWrite, filepath.Join(project, "AGENTS.md.bak")); !got.Allowed {
		t.Fatalf("a non-policy project file must stay writable, got %+v", got)
	}
}

// The kernel must accept the package-execution profile however many projects
// are registered, and enforce the agent-policy floor it carries.
func TestBoundaryAppliesPackageExecutionPlanWithManyRegisteredRoots(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	registeredLongRoots(t, 8)
	project := t.TempDir()
	c := packageExecutionConfinement(t, project)
	if code, out := confinedRun(t, self, c, "/usr/bin/true"); code != 0 {
		t.Fatalf("confined /usr/bin/true exit %d: %s", code, out)
	}
	source := filepath.Join(project, "src", "main.go")
	testutil.FailErr(t, "create source dir", os.MkdirAll(filepath.Dir(source), 0o700))
	if code := confinedExit(t, self, c, "/bin/sh", "-c", `: >> "$1"`, "sh", source); code != 0 {
		t.Fatalf("project write exit %d, want 0", code)
	}
	policy := filepath.Join(project, "src", "Agents.md")
	if code := confinedExit(t, self, c, "/bin/sh", "-c", `: >> "$1"`, "sh", policy); code == 0 {
		t.Fatalf("nested instruction file %s was writable under the agent-policy floor", policy)
	}
}

func TestAgentPolicySourceReleasePreservesCurrentFloor(t *testing.T) {
	roots := registeredLongRoots(t, 2)
	releaseOld := confine.SetAgentPolicyRootsSource(func() []string { return roots[:1] })
	releaseCurrent := confine.SetAgentPolicyRootsSource(func() []string { return roots[1:] })
	t.Cleanup(releaseCurrent)
	releaseOld()
	releaseOld()
	c := confine.Confinement{Roots: []string{t.TempDir()}, Network: confine.NetworkDeny}
	_, err := confine.BuildSeatbeltProfile(c)
	testutil.FailErr(t, "build current floor", err)
	path := filepath.Join(roots[1], "AGENTS.md")
	if got := confine.BoundaryOf(&c).Filesystem.Verdict(confine.AccessWrite, path); got.Allowed || got.Layer != confine.FloorAgentPolicy {
		t.Fatalf("replacement policy floor = %+v", got)
	}
	releaseCurrent()
}

func TestAgentPolicySpecsResolveSymlinkAndDanglingSymlinkPolicyDirs(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	rootSymlink := t.TempDir()
	extDir := t.TempDir()
	danglingTarget := filepath.Join(t.TempDir(), "missing-agents-target")
	testutil.FailErr(t, "symlink .paintedwolf", os.Symlink(extDir, filepath.Join(rootSymlink, ".paintedwolf")))
	testutil.FailErr(t, "dangling symlink .agents", os.Symlink(danglingTarget, filepath.Join(rootSymlink, ".agents")))

	rootNested := t.TempDir()
	testutil.FailErr(t, "mkdir .paintedwolf", os.MkdirAll(filepath.Join(rootNested, ".paintedwolf"), 0o700))
	nestedHooksTarget := filepath.Join(t.TempDir(), "missing-hooks-target")
	testutil.FailErr(t, "dangling symlink hooks", os.Symlink(nestedHooksTarget, filepath.Join(rootNested, ".paintedwolf", "hooks")))
	testutil.FailErr(t, "regular file .agents collision", os.WriteFile(filepath.Join(rootNested, ".agents"), []byte("not-a-dir"), 0o600))

	rootAbsent := t.TempDir()

	roots := []string{rootSymlink, extDir, rootNested, rootAbsent}
	c := confine.Confinement{Roots: roots, Network: confine.NetworkDeny}
	_, err := confine.BuildSeatbeltProfile(c)
	testutil.FailErr(t, "BuildSeatbeltProfile", err)
	boundary := confine.BoundaryOf(&c)

	resolvedSettings := filepath.Join(fspath.CanonicalPath(extDir), "approvals.yaml")
	if got := boundary.Filesystem.Verdict(confine.AccessWrite, resolvedSettings); got.Allowed || got.Layer != confine.FloorAgentPolicy {
		t.Fatalf("symlinked .paintedwolf/approvals.yaml write verdict = %+v, want FloorAgentPolicy", got)
	}
	resolvedDanglingSkills := filepath.Join(fspath.CanonicalPath(danglingTarget), "skills", "SKILL.md")
	if got := boundary.Filesystem.Verdict(confine.AccessWrite, resolvedDanglingSkills); got.Allowed || got.Layer != confine.FloorAgentPolicy {
		t.Fatalf("dangling .agents/skills write verdict = %+v, want FloorAgentPolicy", got)
	}

	allSpecs, err := confine.HardDenyWriteSpecs(c)
	testutil.FailErr(t, "HardDenyWriteSpecs", err)
	var gotFloor []confine.HardDenyWriteSpec
	for _, spec := range allSpecs {
		if spec.Layer == confine.FloorAgentPolicy {
			gotFloor = append(gotFloor, spec)
		}
	}
	canonRoots := make([]string, 0, len(roots))
	for _, r := range roots {
		canonRoots = append(canonRoots, fspath.CanonicalPath(r))
	}
	var wantFloor []confine.HardDenyWriteSpec
	for _, location := range protectedpath.AgentPolicyLocations() {
		for _, r := range canonRoots {
			switch {
			case location.Name != "":
				wantFloor = append(wantFloor, confine.HardDenyWriteSpec{Layer: confine.FloorAgentPolicy, Subpath: r, Regex: location.NameRegex()})
			case location.File != "":
				wantFloor = append(wantFloor, confine.HardDenyWriteSpec{Layer: confine.FloorAgentPolicy, Literal: fspath.CanonicalPath(location.Path(r))})
			default:
				wantFloor = append(wantFloor, confine.HardDenyWriteSpec{Layer: confine.FloorAgentPolicy, Subpath: fspath.CanonicalPath(location.Path(r))})
			}
		}
	}
	sort.SliceStable(wantFloor, func(i, j int) bool {
		if wantFloor[i].Regex != wantFloor[j].Regex {
			return wantFloor[i].Regex < wantFloor[j].Regex
		}
		if wantFloor[i].Subpath != wantFloor[j].Subpath {
			return wantFloor[i].Subpath < wantFloor[j].Subpath
		}
		return wantFloor[i].Literal < wantFloor[j].Literal
	})
	if !reflect.DeepEqual(gotFloor, wantFloor) {
		t.Fatalf("FloorAgentPolicy specs mismatch direct fspath.CanonicalPath:\ngot:  %+v\nwant: %+v", gotFloor, wantFloor)
	}
}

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

func TestAgentPolicyFolderAndUnlinkGrantOpening(t *testing.T) {
	t.Parallel()
	root := resolvedTempDir(t)
	pwDir := filepath.Join(root, ".paintedwolf")
	agentsDir := filepath.Join(root, ".agents")
	testutil.FailErr(t, "mkdir .paintedwolf", os.MkdirAll(pwDir, 0o755))
	testutil.FailErr(t, "mkdir .agents", os.MkdirAll(agentsDir, 0o755))
	testutil.FailErr(t, "write ordinary note", os.WriteFile(filepath.Join(agentsDir, "notes.txt"), []byte("note\n"), 0o600))

	if confine.AgentPolicyFolder("", root) || confine.AgentPolicyFolder("relative", root) {
		t.Fatal("empty or relative paths must not match AgentPolicyFolder")
	}
	if confine.AgentPolicyFolder(pwDir, root) {
		t.Fatal("empty .paintedwolf must not match AgentPolicyFolder")
	}
	if confine.AgentPolicyFolder(agentsDir, root) {
		t.Fatal("unpopulated .agents must not match AgentPolicyFolder")
	}

	approvals := filepath.Join(pwDir, "approvals.yaml")
	testutil.FailErr(t, "write approvals.yaml", os.WriteFile(approvals, []byte("rules: []\n"), 0o600))
	if !confine.AgentPolicyFolder(pwDir, root) {
		t.Fatal("populated .paintedwolf must match AgentPolicyFolder")
	}

	// Without a grant for .paintedwolf, moving it is denied.
	base := confine.BoundaryOf(&confine.Confinement{Roots: []string{root}})
	if got := base.Filesystem.Verdict(confine.AccessWrite, approvals); got.Allowed || got.Layer != confine.FloorAgentPolicy {
		t.Fatalf("approvals.yaml verdict = %+v, want FloorAgentPolicy denial", got)
	}

	// Granting .paintedwolf as a write root or exact write file opens unlink
	// without opening writes to protected files inside it.
	for name, c := range map[string]confine.Confinement{
		"write_root": {Roots: []string{root}, GrantedWriteRoots: []string{pwDir}},
		"write_file": {Roots: []string{root}, GrantedPaths: confine.GrantedPathSet{WriteFiles: []string{pwDir}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := confine.BoundaryOf(&c)
			if got := b.Filesystem.Verdict(confine.AccessWrite, approvals); got.Allowed || got.Layer != confine.FloorAgentPolicy {
				t.Fatalf("approvals.yaml verdict with folder grant = %+v, want FloorAgentPolicy denial", got)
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
