package confine_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

// sessionScratchFixture isolates the control plane under a temporary home and
// returns a confinement whose own scratch is one of two session scratch roots.
func sessionScratchFixture(t *testing.T) (c confine.Confinement, configDir, own, other string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	configDir = filepath.Join(home, ".config", "paintedwolf")
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	own = enginepaths.SessionScratchUnder(configDir, "chat-own")
	other = enginepaths.SessionScratchUnder(configDir, "chat-other")
	for _, dir := range []string{own, other} {
		testutil.FailErr(t, "create scratch", os.MkdirAll(dir, 0o700))
	}
	c = confine.Confinement{
		Roots:      []string{t.TempDir()},
		Workspaces: confine.WorkspaceRoots{SessionScratch: own},
	}
	return c, configDir, own, other
}

// A session's own scratch is its workspace in both lanes: what a command
// writes there it can read back. Every other session's scratch and the rest
// of the control plane stay behind the read floor.
func TestSessionScratchIsReadableAndWritableByItsOwnSession(t *testing.T) {
	c, configDir, own, other := sessionScratchFixture(t)
	writeFixtureFile(t, filepath.Join(configDir, "store.db"))
	boundary := confine.BoundaryOf(&c)
	if !boundary.Applied {
		t.Fatal("scratch confinement did not project an applied boundary")
	}
	allowed := confine.FloorVerdict{Allowed: true}
	controlPlaneRead := confine.FloorVerdict{Layer: confine.FloorReadControlPlane}
	controlPlaneWrite := confine.FloorVerdict{Layer: confine.FloorControlPlane}
	for _, probe := range []boundaryProbe{
		{name: "own scratch write", access: confine.AccessWrite, path: filepath.Join(own, "flow.sh"), want: allowed},
		{name: "own scratch read", access: confine.AccessRead, path: filepath.Join(own, "flow.sh"), exists: true, want: allowed},
		{name: "other session scratch write", access: confine.AccessWrite, path: filepath.Join(other, "flow.sh"), want: controlPlaneWrite},
		{name: "other session scratch read", access: confine.AccessRead, path: filepath.Join(other, "flow.sh"), exists: true, want: controlPlaneRead},
		{name: "control plane store read", access: confine.AccessRead, path: filepath.Join(configDir, "store.db"), exists: true, want: controlPlaneRead},
	} {
		t.Run(probe.name, func(t *testing.T) {
			if probe.exists {
				writeFixtureFile(t, probe.path)
			}
			if got := boundary.Filesystem.Verdict(probe.access, probe.path); got != probe.want {
				t.Fatalf("%s %s = %+v, want %+v", probe.access, probe.path, got, probe.want)
			}
		})
	}
}

// The kernel agrees: a confined command writes its own scratch and reads the
// file back, while another session's scratch stays unreadable.
func TestBoundaryLetsSessionReadBackItsOwnScratch(t *testing.T) {
	self := requireLiveBoundary(t)
	c, _, own, other := sessionScratchFixture(t)
	ownFile := filepath.Join(own, "flow.sh")
	if code := confinedExit(t, self, c, "/bin/sh", "-c", `echo ok > "$1"`, "sh", ownFile); code != 0 {
		t.Fatalf("own scratch write exit = %d, want 0", code)
	}
	if code, out := confinedRun(t, self, c, "/bin/cat", ownFile); code != 0 || out != "ok\n" {
		t.Fatalf("own scratch read exit = %d, out = %q; want 0 and \"ok\\n\"", code, out)
	}
	otherFile := filepath.Join(other, "flow.sh")
	writeFixtureFile(t, otherFile)
	if code := confinedExit(t, self, c, "/bin/cat", otherFile); code == 0 {
		t.Fatal("other session scratch read exit = 0, want denied")
	}
}

// A program that looks for the databases of a chat finds none, not even those
// of its own chat, whose scratch it may use.
func TestBoundaryHidesSessionDatabases(t *testing.T) {
	self := requireLiveBoundary(t)
	c, configDir, own, _ := sessionScratchFixture(t)
	store := filepath.Join(configDir, enginepaths.SessionDatabaseDirName)
	image := filepath.Join(store, "chat-own", "investigation.sqlite3")
	testutil.FailErr(t, "create database folder", os.MkdirAll(filepath.Dir(image), 0o700))
	testutil.FailErr(t, "create database", os.WriteFile(image, []byte("private rows"), 0o600))
	writeFixtureFile(t, filepath.Join(own, "visible.sqlite3"))
	_, found := confinedRun(t, self, c, "/usr/bin/find", own, configDir, "-name", "*.sqlite3")
	if !strings.Contains(found, "visible.sqlite3") || strings.Contains(found, "investigation") {
		t.Fatalf("a search of the state folder found: %s", found)
	}
	alias := filepath.Join(own, "database-link")
	testutil.FailErr(t, "link private database from scratch", os.Symlink(image, alias))
	for _, path := range []string{image, alias} {
		for _, script := range []string{`cat "$1"`, `echo changed >> "$1"`} {
			if code, out := confinedRun(t, self, c, "/bin/sh", "-c", script, "sh", path); code == 0 || strings.Contains(out, "private rows") {
				t.Errorf("%s on %s: exit %d: %s", script, path, code, out)
			}
		}
	}
	for _, script := range []string{`rm "$1"`, `mv "$2" "$2-moved"`, `ln "$1" "$3/linked"`} {
		if code, out := confinedRun(t, self, c, "/bin/sh", "-c", script, "sh", image, store, own); code == 0 || strings.Contains(out, "private rows") {
			t.Errorf("%s: exit %d: %s", script, code, out)
		}
	}
	if got, err := os.ReadFile(image); err != nil || string(got) != "private rows" {
		t.Fatalf("database after the attempts = %q, %v", got, err)
	}
}

func TestKernelLimitsStagingToTheAdmittedGitLaunch(t *testing.T) {
	self := requireLiveBoundary(t)
	other, _, _, _ := sessionScratchFixture(t)
	current := other
	work, err := confine.NewActionWorkspace()
	testutil.FailErr(t, "create private stage", err)
	current.Workspaces.Action = work
	index := filepath.Join(work.Path(), "index")
	if code, out := confinedRun(t, self, current, "/bin/sh", "-c", `echo staged > "$1" && cat "$1"`, "sh", index); code != 0 || out != "staged\n" {
		t.Fatalf("Git launch could not use its stage: %d, %q", code, out)
	}
	if code, _ := confinedRun(t, self, other, "/bin/cat", index); code == 0 {
		t.Fatal("another command in the same session read the stage")
	}
	if code := confinedExit(t, self, other, "/bin/sh", "-c", `echo changed > "$1"`, "sh", index); code == 0 {
		t.Fatal("another command in the same session wrote the stage")
	}
}

func TestActionWorkspaceIsPrivateToItsLaunch(t *testing.T) {
	shared, _, own, _ := sessionScratchFixture(t)
	work, err := confine.NewActionWorkspace()
	testutil.FailErr(t, "create action workspace", err)
	private := shared
	private.Workspaces.Action = work
	file := filepath.Join(work.Path(), "index")
	writeFixtureFile(t, file)
	for _, access := range []confine.FilesystemAccess{confine.AccessRead, confine.AccessWrite} {
		if verdict := confine.BoundaryOf(&shared).Filesystem.Verdict(access, file); verdict.Allowed {
			t.Fatalf("other command in this session can %s %s", access, file)
		}
		fs := confine.BoundaryOf(&private).Filesystem
		if !fs.Verdict(access, file).Allowed || !fs.Verdict(access, filepath.Join(own, "file")).Allowed || fs.Verdict(access, filepath.Dir(work.Path())).Allowed {
			t.Fatalf("action workspace or session %s scope differs from admission", access)
		}
	}
}
