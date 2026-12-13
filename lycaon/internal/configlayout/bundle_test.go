package configlayout

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/testutil"
)

// platformInstalls is every platform with conventions, with its declared
// layout or none.
func platformInstalls() map[hostos.CatalogPlatform]Install {
	out := map[hostos.CatalogPlatform]Install{}
	for _, platform := range hostos.Platforms() {
		out[platform] = installs[platform]
	}
	return out
}

func TestInstalledMacOSHostFindsOuterPayloads(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "canonicalize fixture root", err)
	contents := filepath.Join(root, "Painted Wolf Code.app", "Contents")
	host := filepath.Join(contents, "Helpers", "Painted Wolf Code engine.app", "Contents", "MacOS", "pw")
	testutil.FailErr(t, "create helper directory", os.MkdirAll(filepath.Dir(host), 0o755))
	testutil.FailErr(t, "write helper fixture", os.WriteFile(host, []byte("fixture"), 0o755))
	paths := []string{host}
	if runtime.GOOS != "windows" {
		link := filepath.Join(root, "pw")
		testutil.FailErr(t, "create installed CLI link", os.Symlink(host, link))
		paths = append(paths, link)
	}
	for _, path := range paths {
		if got := MacOSAppContents(path); got != contents {
			t.Errorf("app contents for %q = %q, want %q", path, got, contents)
		}
		for platform, install := range platformInstalls() {
			want := ""
			if install.AppBundle {
				want = filepath.Join(contents, "Resources", "engine-root")
			}
			if got := engineRootForExecutable(path, install); got != want {
				t.Errorf("%s payloads for %q = %q, want %q", platform, path, got, want)
			}
		}
	}
}

func TestMacOSHostDoesNotInventAnOuterBundle(t *testing.T) {
	root := t.TempDir()
	for _, relative := range []string{
		"pw", "host-bundle/Painted Wolf Code engine.app/Contents/MacOS/pw",
		"App.app/Contents/Helpers/Painted Wolf Code engine.app/Contents/MacOS/pw-other",
	} {
		path := filepath.Join(root, filepath.FromSlash(relative))
		testutil.FailErr(t, "create standalone directory", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write standalone fixture", os.WriteFile(path, []byte("fixture"), 0o755))
		if got := MacOSAppContents(path); got != "" {
			t.Errorf("invented outer bundle for %q: %q", path, got)
		}
	}
	if got := MacOSAppContents(filepath.Join(root, "missing")); got != "" {
		t.Errorf("invented outer bundle for missing executable: %q", got)
	}
}

func TestEngineRootExplicitPayloadWins(t *testing.T) {
	root := t.TempDir()
	t.Setenv(EnvEngineRoot, root)
	if got := EngineRoot(); got != root {
		t.Fatalf("engine root = %q, want explicit payload %q", got, root)
	}
}

func TestSiblingExecutableFollowsTheHostLayout(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "canonicalize fixture root", err)
	write := func(path string, mode os.FileMode) {
		testutil.FailErr(t, "create fixture directory", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write fixture", os.WriteFile(path, []byte("fixture"), mode))
	}
	contents := filepath.Join(root, "Painted Wolf Code.app", "Contents")
	host := filepath.Join(contents, "Helpers", "Painted Wolf Code engine.app", "Contents", "MacOS", "pw")
	write(host, 0o755)
	write(filepath.Join(contents, "MacOS", "helper"), 0o755)
	flat := filepath.Join(root, "build", "lycaon-dev")
	write(flat, 0o755)
	for _, platform := range hostos.Platforms() {
		conventions := platform.Conventions()
		install := platformInstalls()[platform]
		helper := conventions.ExecutableName("helper")
		write(filepath.Join(contents, "MacOS", helper), 0o755)
		write(filepath.Join(root, "build", helper), 0o755)
		inert := conventions.ExecutableName("inert")
		write(filepath.Join(root, "build", inert), 0o644)

		want := ""
		if install.AppBundle {
			want = filepath.Join(contents, "MacOS", helper)
		}
		if got := siblingExecutable(host, "helper", install, conventions); got != want {
			t.Errorf("%s sibling of the bundled host = %q, want %q", platform, got, want)
		}
		if got, want := siblingExecutable(flat, "helper", install, conventions), filepath.Join(root, "build", helper); got != want {
			t.Errorf("%s development sibling = %q, want %q", platform, got, want)
		}
		wantInert := ""
		if !conventions.PermissionBits {
			wantInert = filepath.Join(root, "build", inert)
		}
		if got := siblingExecutable(flat, "inert", install, conventions); got != wantInert {
			t.Errorf("%s sibling without execute permission = %q, want %q", platform, got, wantInert)
		}
		if got := siblingExecutable(flat, "missing", install, conventions); got != "" {
			t.Errorf("%s resolved a missing sibling: %q", platform, got)
		}
	}
}

func TestLinuxPackagedHostFindsTheEngineRoot(t *testing.T) {
	installRoot, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "canonicalize install root", err)
	host := filepath.Join(installRoot, "bin", "pw")
	testutil.FailErr(t, "create bin directory", os.MkdirAll(filepath.Dir(host), 0o755))
	testutil.FailErr(t, "write host fixture", os.WriteFile(host, []byte("fixture"), 0o755))
	paths := []string{host, filepath.Join(installRoot, "bin", "..", "bin", "pw")}
	if runtime.GOOS != "windows" {
		link := filepath.Join(t.TempDir(), "pw")
		testutil.FailErr(t, "create PATH symlink", os.Symlink(host, link))
		paths = append(paths, link)
	}
	want := filepath.Join(installRoot, LinuxEngineRootDirName)
	for _, path := range paths {
		if got := linuxEngineRootForExecutable(path, installRoot); got != want {
			t.Errorf("engine root for %q = %q, want %q", path, got, want)
		}
	}
}

func TestLinuxHostOutsideTheInstallRootHasNoEngineRoot(t *testing.T) {
	installRoot, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "canonicalize install root", err)
	write := func(path string) {
		testutil.FailErr(t, "create fixture directory", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write fixture", os.WriteFile(path, []byte("fixture"), 0o755))
	}
	elsewhere := filepath.Join(filepath.Dir(installRoot), filepath.Base(installRoot)+"-other", "bin", "pw")
	write(elsewhere)
	atRoot := filepath.Join(installRoot, "pw")
	write(atRoot)
	inPayload := filepath.Join(installRoot, LinuxEngineRootDirName, "pw")
	write(inPayload)
	for _, path := range []string{elsewhere, atRoot, inPayload, filepath.Join(installRoot, "bin", "missing")} {
		if got := linuxEngineRootForExecutable(path, installRoot); got != "" {
			t.Errorf("engine root for %q = %q, want none", path, got)
		}
	}
	packaged := filepath.Join(installRoot, "bin", "pw")
	write(packaged)
	for platform, install := range platformInstalls() {
		if got := engineRootForExecutable(packaged, install); got != "" {
			t.Errorf("%s resolved a package layout outside its declared root: %q", platform, got)
		}
		rooted, want := install, ""
		if install.PackageRoot != "" {
			rooted.PackageRoot = installRoot
			want = filepath.Join(installRoot, LinuxEngineRootDirName)
		}
		if got := engineRootForExecutable(packaged, rooted); got != want {
			t.Errorf("%s engine root for its own package layout = %q, want %q", platform, got, want)
		}
	}
}
