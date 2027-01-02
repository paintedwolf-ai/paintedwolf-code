package confine_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func mkdirFixture(t *testing.T, path string) {
	t.Helper()
	testutil.FailErr(t, "create fixture dir", os.MkdirAll(path, 0o700))
}

// TestRefusalGrantsReportRefusedPathsDirectly verifies D22: refusals report the
// refused paths themselves (no derived containing directory or repository tree),
// deduplicated by containment, marking refused folder creations with trailing "/".
func TestRefusalGrantsReportRefusedPathsDirectly(t *testing.T) {
	dir := fspath.CanonicalPath(t.TempDir())
	file := filepath.Join(dir, "sub", "out.txt")
	if got := confine.FloorOutsideWriteRoots.Recovery().GrantPath(file); got != file {
		t.Fatalf("outside write GrantPath(%q) = %q, want %q", file, got, file)
	}

	newDir := filepath.Join(dir, "newdir")
	child := filepath.Join(newDir, "notes.txt")
	refusals := confine.SandboxRefusals{
		Refusals: []confine.SandboxRefusal{
			{Operation: "file-write-create", Target: newDir, Recovery: confine.RecoverWriteRoot, Grant: newDir, Layer: confine.FloorOutsideWriteRoots, CreatesDirectory: true},
			{Operation: "file-write-create", Target: child, Recovery: confine.RecoverWriteRoot, Grant: child, Layer: confine.FloorOutsideWriteRoots},
		},
	}
	got := refusals.Grants(confine.AccessWrite)
	want := []string{newDir + "/"}
	if !slices.Equal(got, want) {
		t.Fatalf("Grants(AccessWrite) = %v, want %v", got, want)
	}
}

// An ancestor grant keeps the control-plane and credential floors in force.
func TestBroadWriteGrantKeepsInnerFloors(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	config := filepath.Join(home, ".config")
	control := filepath.Join(config, "paintedwolf")
	t.Setenv("LYCAON_CONFIG_DIR", control)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	mkdirFixture(t, control)
	confine.SetCredentialStorePathsSource(func() []string { return []string{"~/.config/gh/"} })
	t.Cleanup(func() { confine.SetCredentialStorePathsSource(nil) })
	repo := filepath.Join(home, "src", "repo")
	mkdirFixture(t, filepath.Join(repo, ".git"))

	if refused, code := confine.GrantedWriteRootRefused(config, ""); refused {
		t.Fatalf("a reviewed ~/.config grant was refused: %s", code)
	}
	c := confine.Confinement{Roots: []string{t.TempDir()}, GrantedWriteRoots: []string{config, repo}}
	boundary := confine.BoundaryOf(&c)
	if !boundary.Applied {
		t.Fatal("fixture confinement did not project an applied boundary")
	}
	allowed := confine.FloorVerdict{Allowed: true}
	for _, probe := range []boundaryProbe{
		{name: "tool settings under the grant", access: confine.AccessWrite, path: filepath.Join(config, "tool", "settings.json"), want: allowed},
		{name: "control plane under the grant", access: confine.AccessWrite, path: filepath.Join(control, "approvals.yaml"), want: confine.FloorVerdict{Layer: confine.FloorControlPlane}},
		{name: "credential store under the grant", access: confine.AccessWrite, path: filepath.Join(config, "gh", "hosts.yml"), want: confine.FloorVerdict{Layer: confine.FloorProtected}},
		{name: "build output in a granted checkout", access: confine.AccessWrite, path: filepath.Join(repo, "site", "index.html"), want: allowed},
		// Agent policy guards the attached project's instruction files, not another checkout's.
		{name: "instruction file in a granted checkout", access: confine.AccessWrite, path: filepath.Join(repo, "AGENTS.md"), want: allowed},
	} {
		t.Run(probe.name, func(t *testing.T) {
			if got := boundary.Filesystem.Verdict(probe.access, probe.path); got != probe.want {
				t.Fatalf("%s %s = %+v, want %+v", probe.access, probe.path, got, probe.want)
			}
		})
	}
}
