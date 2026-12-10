package gitengine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestResolvePrefersStructuredEngineRoot(t *testing.T) {
	t.Setenv(EnvGitBinary, "")
	t.Setenv(EnvTest, "")

	engineRoot := t.TempDir()
	t.Setenv("LYCAON_ENGINE_ROOT", engineRoot)
	layout := pinnedLayout(t)
	bin := filepath.Join(engineRoot, "gitengine", filepath.FromSlash(layout.Git))
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(bin), 0o755))
	writeStubGit(t, bin, pinnedReportedVersion(t))
	path, err := resolve()
	testutil.FailErr(t, "resolve Git installation", err)
	if path.binary != bin {
		t.Fatalf("binary = %q, want engine-root binary %q", path.binary, bin)
	}
	if want := filepath.Join(engineRoot, "gitengine", filepath.FromSlash(layout.LFS)); path.lfs != want {
		t.Fatalf("LFS path = %q, want %q", path.lfs, want)
	}
}

// Every pinned platform's layout locates its binaries from the git
// executable, and a bundled binary is found only when the platform's
// conventions let it run.
func TestEachPinnedLayoutLocatesItsToolchain(t *testing.T) {
	t.Parallel()
	layouts, err := DeclaredLayouts()
	testutil.FailErr(t, "read pinned layouts", err)
	platforms := hostos.Platforms()
	for key, layout := range layouts {
		root := filepath.Join(t.TempDir(), "engine")
		toolchain := filepath.Join(root, "gitengine")
		bin := filepath.Join(toolchain, filepath.FromSlash(layout.Git))
		if got := layout.Root(bin); got != toolchain {
			t.Errorf("%s root of %q = %q, want %q", key, bin, got, toolchain)
		}
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(bin), 0o755))
		testutil.FailErr(t, "write", os.WriteFile(bin, nil, 0o644))
		for _, platform := range platforms {
			c := platform.Conventions()
			want := ""
			if !c.PermissionBits {
				want = bin
			}
			if got := bundledBinary(root, layout, c); got != want {
				t.Errorf("%s under %s conventions found %q, want %q", key, platform, got, want)
			}
		}
		testutil.FailErr(t, "chmod", os.Chmod(bin, 0o755))
		for _, platform := range platforms {
			if got := bundledBinary(root, layout, platform.Conventions()); got != bin {
				t.Errorf("%s under %s conventions missed the executable: %q", key, platform, got)
			}
		}
	}
}

// A layout path outside the toolchain root is refused.
func TestPinRefusesLayoutOutsideTheRoot(t *testing.T) {
	t.Parallel()
	valid := platformPin{ReportedVersion: "2.56.1", Git: "bin/git", LFS: "bin/git-lfs", ExecPath: "libexec/git-core"}
	for _, broken := range []func(*platformPin){
		func(p *platformPin) { p.Git = "" },
		func(p *platformPin) { p.LFS = "../git-lfs" },
		func(p *platformPin) { p.ExecPath = "/libexec/git-core" },
		func(p *platformPin) { p.RuntimePath = []string{"usr/bin", "../bin"} },
	} {
		pin := valid
		broken(&pin)
		p := pinFile{GitVersion: "2.56.1", Platforms: map[string]platformPin{"linux-amd64": pin}}
		if _, err := resolvePlatform(p, "linux", "amd64"); err == nil {
			t.Errorf("accepted layout %+v", pin)
		}
	}
}

func TestPlatformPinKeys(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		goos, goarch, want string
	}{
		{goos: "darwin", goarch: "arm64", want: "darwin-arm64"},
		{goos: "linux", goarch: "amd64", want: "linux-amd64"},
		{goos: "linux", goarch: "arm64", want: "linux-arm64"},
		{goos: "windows", goarch: "amd64", want: "windows-amd64"},
	} {
		if got := platformKey(tt.goos, tt.goarch); got != tt.want {
			t.Fatalf("platformKey(%q, %q) = %q, want %q", tt.goos, tt.goarch, got, tt.want)
		}
	}
}

func TestResolveNoPathFallback(t *testing.T) {
	t.Setenv(EnvGitBinary, "")
	t.Setenv(EnvTest, "")
	t.Setenv("LYCAON_ENGINE_ROOT", "")

	_, err := resolve()
	var ue *UnavailableError
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v (%T), want UnavailableError", err, err)
	}
	if ue.Reason != "missing" {
		t.Fatalf("Reason = %q, want missing", ue.Reason)
	}
}

func TestTestSeamRequiresTestEnv(t *testing.T) {
	root := t.TempDir()
	seam := filepath.Join(root, "seam-git")
	writeStubGit(t, seam, pinnedReportedVersion(t))

	t.Setenv("LYCAON_ENGINE_ROOT", "")

	t.Setenv(EnvGitBinary, seam)
	t.Setenv(EnvTest, "")
	_, err := resolve()
	var ignored *UnavailableError
	if !errors.As(err, &ignored) {
		t.Fatalf("without LYCAON_TEST, seam must be ignored; err=%v", err)
	}

	t.Setenv(EnvGitBinary, seam)
	t.Setenv(EnvTest, "1")
	got, err := resolve()
	testutil.FailErr(t, "BinaryPath with test seam", err)
	if got.binary != seam {
		t.Fatalf("binary = %q, want seam %q", got.binary, seam)
	}
}

func TestVersionMismatchIsError(t *testing.T) {
	t.Setenv(EnvGitBinary, "")
	t.Setenv(EnvTest, "")

	stageEngineGit(t, "0.0.1")
	_, err := resolve()
	var ue *UnavailableError
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v (%T), want UnavailableError", err, err)
	}
	if ue.Reason != "version_mismatch" {
		t.Fatalf("Reason = %q, want version_mismatch", ue.Reason)
	}
	if ue.Expected != pinnedReportedVersion(t) {
		t.Fatalf("Expected = %q, want %q", ue.Expected, pinnedReportedVersion(t))
	}
	if ue.Found != "0.0.1" {
		t.Fatalf("Found = %q, want 0.0.1", ue.Found)
	}
}

func TestVersionAssertedOnce(t *testing.T) {
	t.Setenv(EnvGitBinary, "")
	t.Setenv(EnvTest, "")

	_, bin := stageEngineGit(t, pinnedReportedVersion(t))

	load := newResolver()
	first, err := load()
	testutil.FailErr(t, "resolve staged Git", err)
	if first.binary != bin {
		t.Fatalf("first binary = %q, want %q", first.binary, bin)
	}
	testutil.FailErr(t, "remove staged Git", os.Remove(bin))
	cached, err := load()
	testutil.FailErr(t, "reuse cached Git", err)
	if cached != first {
		t.Fatalf("cached installation = %+v, want %+v", cached, first)
	}
	_, err = newResolver()()
	var unavailable *UnavailableError
	if !errors.As(err, &unavailable) || unavailable.Reason != "missing" {
		t.Fatalf("fresh resolution error = %v, want missing binary", err)
	}
}

func TestEmptyHooksDirIsEmptyAndRestrictive(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)

	dir, err := EmptyHooksDir()
	testutil.FailErr(t, "EmptyHooksDir", err)

	st, err := os.Stat(dir)
	testutil.FailErr(t, "stat hooks dir", err)
	if !st.IsDir() {
		t.Fatalf("%s is not a directory", dir)
	}
	if perm := st.Mode().Perm(); perm != 0o500 {
		t.Fatalf("mode = %04o, want 0500", perm)
	}
	ents, err := os.ReadDir(dir)
	testutil.FailErr(t, "readdir", err)
	if len(ents) != 0 {
		t.Fatalf("hooks dir has %d entries, want 0", len(ents))
	}

	testutil.FailErr(t, "chmod writable", os.Chmod(dir, 0o700))
	plant := filepath.Join(dir, "pre-commit")
	testutil.FailErr(t, "plant hook", os.WriteFile(plant, []byte("evil"), 0o644))
	testutil.FailErr(t, "chmod restore", os.Chmod(dir, 0o500))
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	_, err = EmptyHooksDir()
	if err == nil {
		t.Fatal("EmptyHooksDir succeeded with a planted file")
	}

	testutil.FailErr(t, "chmod cleanup", os.Chmod(dir, 0o700))
	testutil.FailErr(t, "remove plant", os.Remove(plant))
}

func TestEmptyHooksDirRechecksEachCall(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)

	dir, err := EmptyHooksDir()
	testutil.FailErr(t, "EmptyHooksDir", err)

	testutil.FailErr(t, "chmod for removal", os.Chmod(dir, 0o700))
	testutil.FailErr(t, "remove hooks dir", os.RemoveAll(dir))

	again, err := EmptyHooksDir()
	testutil.FailErr(t, "EmptyHooksDir after removal", err)
	if again != dir {
		t.Fatalf("recreated at %s, want %s", again, dir)
	}
	st, err := os.Stat(again)
	testutil.FailErr(t, "stat recreated", err)
	if perm := st.Mode().Perm(); perm != 0o500 {
		t.Fatalf("recreated mode = %04o, want 0500", perm)
	}

	testutil.FailErr(t, "chmod writable", os.Chmod(dir, 0o700))
	plant := filepath.Join(dir, "post-checkout")
	testutil.FailErr(t, "plant hook", os.WriteFile(plant, []byte("evil"), 0o600))
	testutil.FailErr(t, "chmod restore", os.Chmod(dir, 0o500))
	if _, err := EmptyHooksDir(); err == nil {
		t.Fatal("EmptyHooksDir succeeded with a file planted after first use")
	}

	testutil.FailErr(t, "chmod cleanup", os.Chmod(dir, 0o700))
	testutil.FailErr(t, "remove plant", os.Remove(plant))
}

func writeStubGit(t *testing.T, path, version string) {
	t.Helper()
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then\n  echo 'git version %s'\n  exit 0\nfi\necho 'unexpected' >&2\nexit 1\n", version)
	testutil.FailErr(t, "write stub", os.WriteFile(path, []byte(script), 0o755))
}

func pinnedLayout(t *testing.T) Layout {
	t.Helper()
	layout, err := PinnedLayout()
	testutil.FailErr(t, "load pinned layout", err)
	return layout
}

func pinnedReportedVersion(t *testing.T) string {
	t.Helper()
	version, err := loadPinnedReportedVersion()
	testutil.FailErr(t, "load reported Git version", err)
	return version
}

func stageEngineGit(t *testing.T, version string) (engineRoot, bin string) {
	t.Helper()
	engineRoot = t.TempDir()
	t.Setenv("LYCAON_ENGINE_ROOT", engineRoot)
	bin = filepath.Join(engineRoot, "gitengine", filepath.FromSlash(pinnedLayout(t).Git))
	testutil.FailErr(t, "mkdir staged Git", os.MkdirAll(filepath.Dir(bin), 0o755))
	writeStubGit(t, bin, version)
	return engineRoot, bin
}

func TestEmbeddedPinDecodesPerPlatformOverridesAndInheritedVersions(t *testing.T) {
	t.Parallel()
	data, err := config.Read(config.GitEnginePin)
	testutil.FailErr(t, "read embedded gitengine pin.yaml", err)

	var p pinFile
	testutil.FailErr(t, "strictly decode embedded gitengine pin.yaml", config.DecodeYAML(data, &p))

	// All four shipped platforms inherit top-level versions (2.56.1 / 3.8.1).
	for _, tc := range []struct {
		goos, goarch string
	}{
		{goos: "darwin", goarch: "arm64"},
		{goos: "linux", goarch: "amd64"},
		{goos: "linux", goarch: "arm64"},
		{goos: "windows", goarch: "amd64"},
	} {
		platform, err := resolvePlatform(p, tc.goos, tc.goarch)
		testutil.FailErr(t, "resolve inherited platform "+tc.goos+"/"+tc.goarch, err)
		gitV, lfsV, reported := platform.gitVersion, platform.lfsVersion, platform.reportedVersion
		if gitV != p.GitVersion || lfsV != p.LFSVersion {
			t.Fatalf("%s/%s = (%q, %q), want inherited (%q, %q)", tc.goos, tc.goarch, gitV, lfsV, p.GitVersion, p.LFSVersion)
		}
		if reported == "" {
			t.Fatalf("%s/%s reported_version is empty", tc.goos, tc.goarch)
		}
	}

	// Explicit per-platform overrides (synthetic)
	layout := platformPin{Git: "bin/git", LFS: "bin/git-lfs", ExecPath: "libexec/git-core"}
	linux, darwin, windows := layout, layout, layout
	linux.GitVersion, linux.LFSVersion, linux.ReportedVersion = "2.53.0", "3.7.1", "2.53.0"
	darwin.ReportedVersion = "2.56.1"
	windows.ReportedVersion = "2.56.1.windows.1"
	synthetic := pinFile{
		GitVersion: "2.56.1",
		LFSVersion: "3.8.1",
		Platforms:  map[string]platformPin{"linux-amd64": linux, "darwin-arm64": darwin, "windows-amd64": windows},
	}
	versions := func(goos, goarch string) (string, string, string, error) {
		platform, err := resolvePlatform(synthetic, goos, goarch)
		return platform.gitVersion, platform.lfsVersion, platform.reportedVersion, err
	}
	gitV, lfsV, reported, err := versions("linux", "amd64")
	testutil.FailErr(t, "resolve overridden linux/amd64", err)
	if gitV != "2.53.0" || lfsV != "3.7.1" || reported != "2.53.0" {
		t.Fatalf("linux/amd64 = (%q, %q, %q), want (2.53.0, 3.7.1, 2.53.0)", gitV, lfsV, reported)
	}
	gitV, lfsV, reported, err = versions("darwin", "arm64")
	testutil.FailErr(t, "resolve inherited darwin/arm64", err)
	if gitV != "2.56.1" || lfsV != "3.8.1" || reported != "2.56.1" {
		t.Fatalf("darwin/arm64 = (%q, %q, %q), want (2.56.1, 3.8.1, 2.56.1)", gitV, lfsV, reported)
	}
	gitV, lfsV, reported, err = versions("windows", "amd64")
	testutil.FailErr(t, "resolve inherited windows/amd64", err)
	if gitV != "2.56.1" || lfsV != "3.8.1" || reported != "2.56.1.windows.1" {
		t.Fatalf("windows/amd64 = (%q, %q, %q), want (2.56.1, 3.8.1, 2.56.1.windows.1)", gitV, lfsV, reported)
	}
	if _, _, _, err := versions("freebsd", "amd64"); err == nil {
		t.Fatal("expected error for missing platform entry")
	}
}
