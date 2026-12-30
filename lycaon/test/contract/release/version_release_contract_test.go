package contract

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestVersionFileSemver(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "VERSION"))
	contractcheck.FailErr(t, "read VERSION", err)
	ver := strings.TrimSpace(string(raw))
	cmd := exec.Command("python3", filepath.Join(root, "scripts", "semver-compare.py"), "eq", ver, ver)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("VERSION = %q is not complete SemVer: %v\n%s", ver, err, output)
	}
}

func TestReleaseMetadataProjectsSemverAndNativeVersions(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	cases := []struct {
		version, channel, native, windowsPackage string
		prerelease                               bool
	}{
		{"1.0.0-rc.1", "preview", "1.0.0", "1.0.42", true},
		{"1.0.0", "stable", "1.0.0", "1.0.42", false},
		{"2.7.3-beta.4+ci.9", "preview", "2.7.3", "2.7.42", true},
	}
	for _, tc := range cases {
		t.Run(tc.version, func(t *testing.T) {
			dir := t.TempDir()
			contractcheck.FailErr(t, "write VERSION", os.WriteFile(filepath.Join(dir, "VERSION"), []byte(tc.version+"\n"), 0o644))
			contractcheck.FailErr(t, "write RELEASE_BUILD", os.WriteFile(filepath.Join(dir, "RELEASE_BUILD"), []byte("42\n"), 0o644))
			contractcheck.FailErr(t, "create packaging", os.Mkdir(filepath.Join(dir, "packaging"), 0o755))
			keys, err := os.ReadFile(filepath.Join(root, "packaging", "update-keys.json"))
			contractcheck.FailErr(t, "read update keys", err)
			contractcheck.FailErr(t, "write update keys", os.WriteFile(filepath.Join(dir, "packaging", "update-keys.json"), keys, 0o644))
			cmd := exec.Command("python3", filepath.Join(root, "scripts", "release-metadata.py"), "--root", dir)
			out, err := cmd.Output()
			contractcheck.FailErr(t, "derive release metadata", err)
			var got struct {
				ProductVersion        string `json:"product_version"`
				Channel               string `json:"channel"`
				NativeVersion         string `json:"native_version"`
				WindowsPackageVersion string `json:"windows_package_version"`
				GitHubPrerelease      bool   `json:"github_prerelease"`
			}
			contractcheck.FailErr(t, "decode release metadata", json.Unmarshal(out, &got))
			if got.ProductVersion != tc.version || got.Channel != tc.channel ||
				got.NativeVersion != tc.native || got.WindowsPackageVersion != tc.windowsPackage ||
				got.GitHubPrerelease != tc.prerelease {
				t.Fatalf("metadata = %+v", got)
			}
		})
	}
}

func TestReleaseMetadataRejectsNonPortableBuildNumbers(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	keys, err := os.ReadFile(filepath.Join(root, "packaging", "update-keys.json"))
	contractcheck.FailErr(t, "read update keys", err)
	makeFixture := func(t *testing.T, build string) string {
		t.Helper()
		dir := t.TempDir()
		contractcheck.FailErr(t, "write VERSION", os.WriteFile(filepath.Join(dir, "VERSION"), []byte("1.0.0\n"), 0o644))
		contractcheck.FailErr(t, "write RELEASE_BUILD", os.WriteFile(filepath.Join(dir, "RELEASE_BUILD"), []byte(build+"\n"), 0o644))
		contractcheck.FailErr(t, "create packaging", os.Mkdir(filepath.Join(dir, "packaging"), 0o755))
		contractcheck.FailErr(t, "write update keys", os.WriteFile(filepath.Join(dir, "packaging", "update-keys.json"), keys, 0o644))
		return dir
	}

	for _, build := range []string{"1", "65535"} {
		dir := makeFixture(t, build)
		cmd := exec.Command("python3", filepath.Join(root, "scripts", "release-metadata.py"), "--root", dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("portable RELEASE_BUILD=%q was rejected: %v\n%s", build, err, out)
		}
	}
	for _, build := range []string{"0", "01", "65536", "candidate"} {
		dir := makeFixture(t, build)
		cmd := exec.Command("python3", filepath.Join(root, "scripts", "release-metadata.py"), "--root", dir)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("RELEASE_BUILD=%q was accepted", build)
		}
		if !strings.Contains(strings.ToLower(string(out)), "release build") {
			t.Fatalf("RELEASE_BUILD=%q failed for an unrelated reason: %s", build, out)
		}
	}
}

func TestReleaseSemverPrecedenceCoversCandidatePromotion(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	ordered := []string{
		"1.0.0-alpha",
		"1.0.0-alpha.1",
		"1.0.0-beta.2",
		"1.0.0-beta.11",
		"1.0.0-rc.1",
		"1.0.0-rc.2",
		"1.0.0",
		"1.0.1-rc.1",
	}
	for index := 1; index < len(ordered); index++ {
		cmd := exec.Command(
			"python3", filepath.Join(root, "scripts", "semver-compare.py"),
			"gt", ordered[index], ordered[index-1],
		)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s must be newer than %s: %v\n%s", ordered[index], ordered[index-1], err, output)
		}
	}
	cmd := exec.Command(
		"python3", filepath.Join(root, "scripts", "semver-compare.py"),
		"eq", "1.0.0+build.2", "1.0.0+build.1",
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build metadata must not change precedence: %v\n%s", err, output)
	}
	cmd = exec.Command(
		"python3", filepath.Join(root, "scripts", "semver-compare.py"),
		"eq", "v1.0.0", "v1.0.0",
	)
	if err := cmd.Run(); err == nil {
		t.Fatal("product versions accepted a tag prefix")
	}
}

func TestReleaseSourceValidationAcceptsRootCommitAndRequiresIncreasingBuild(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	repo := t.TempDir()
	keys, err := os.ReadFile(filepath.Join(root, "packaging", "update-keys.json"))
	contractcheck.FailErr(t, "read release key registry", err)
	contractcheck.FailErr(t, "create packaging fixture", os.MkdirAll(filepath.Join(repo, "packaging"), 0o755))
	contractcheck.FailErr(t, "write release key registry", os.WriteFile(filepath.Join(repo, "packaging", "update-keys.json"), keys, 0o644))
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("git", "init", "-b", "main")
	run("git", "config", "user.name", "Release Test")
	run("git", "config", "user.email", "release@example.com")
	contractcheck.FailErr(t, "write VERSION", os.WriteFile(filepath.Join(repo, "VERSION"), []byte("0.9.0\n"), 0o644))
	contractcheck.FailErr(t, "write RELEASE_BUILD", os.WriteFile(filepath.Join(repo, "RELEASE_BUILD"), []byte("1\n"), 0o644))
	run("git", "add", "VERSION", "RELEASE_BUILD", "packaging/update-keys.json")
	run("git", "commit", "-m", "Preview release")
	script := filepath.Join(root, "scripts", "release-source-validate.sh")
	if output := run("bash", script, "v0.9.0", run("git", "rev-parse", "HEAD"), "refs/heads/main"); output != "" {
		t.Fatalf("root commit validation produced diagnostics: %s", output)
	}
	run("git", "tag", "v0.9.0")
	contractcheck.FailErr(t, "write VERSION", os.WriteFile(filepath.Join(repo, "VERSION"), []byte("1.0.0\n"), 0o644))
	contractcheck.FailErr(t, "write RELEASE_BUILD", os.WriteFile(filepath.Join(repo, "RELEASE_BUILD"), []byte("2\n"), 0o644))
	run("git", "add", "VERSION", "RELEASE_BUILD")
	run("git", "commit", "-m", "Initial public release")
	sha := run("git", "rev-parse", "HEAD")
	run("bash", script, "v1.0.0", sha, "refs/heads/main")
	run("git", "tag", "v1.0.0")

	// Advancing the checkout must not change the metadata of the selected source.
	contractcheck.FailErr(t, "advance VERSION", os.WriteFile(filepath.Join(repo, "VERSION"), []byte("1.0.1\n"), 0o644))
	contractcheck.FailErr(t, "advance RELEASE_BUILD", os.WriteFile(filepath.Join(repo, "RELEASE_BUILD"), []byte("3\n"), 0o644))
	run("git", "add", "VERSION", "RELEASE_BUILD")
	run("git", "commit", "-m", "Later main work")
	run("bash", script, "v1.0.0", sha, "refs/heads/main")
	run("git", "checkout", "-b", "unlanded")
	contractcheck.FailErr(t, "write unlanded VERSION", os.WriteFile(filepath.Join(repo, "VERSION"), []byte("1.9.0\n"), 0o644))
	run("git", "add", "VERSION")
	run("git", "commit", "-m", "Unlanded source")
	unlanded := run("git", "rev-parse", "HEAD")
	run("git", "checkout", "main")
	unlandedCmd := exec.Command("bash", script, "v1.9.0", unlanded, "refs/heads/main")
	unlandedCmd.Dir = repo
	if output, err := unlandedCmd.CombinedOutput(); err == nil || !strings.Contains(string(output), "has not landed") {
		t.Fatalf("unlanded source was accepted: %v\n%s", err, output)
	}
	contractcheck.FailErr(t, "restore stale build fixture", os.WriteFile(filepath.Join(repo, "RELEASE_BUILD"), []byte("2\n"), 0o644))

	contractcheck.FailErr(t, "write VERSION", os.WriteFile(filepath.Join(repo, "VERSION"), []byte("1.0.1-rc.1\n"), 0o644))
	run("git", "add", "VERSION", "RELEASE_BUILD")
	run("git", "commit", "-m", "Candidate with stale build number")
	sha = run("git", "rev-parse", "HEAD")
	cmd := exec.Command("bash", script, "v1.0.1-rc.1", sha, "refs/heads/main")
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if output, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(output), "must exceed prior release build") {
		t.Fatalf("stale release build was accepted: %v\n%s", err, output)
	}
}

func TestProductAndNativeVersionProjectionsAreSynchronized(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	cmd := exec.Command("python3", filepath.Join(root, "scripts", "release-metadata.py"))
	out, err := cmd.Output()
	contractcheck.FailErr(t, "derive release metadata", err)
	var metadata struct {
		ProductVersion     string `json:"product_version"`
		NativeVersion      string `json:"native_version"`
		MacOSBundleVersion string `json:"macos_bundle_version"`
	}
	contractcheck.FailErr(t, "decode release metadata", json.Unmarshal(out, &metadata))
	var packageJSON, tauriJSON map[string]any
	contractcheck.FailErr(t, "parse package.json", json.Unmarshal([]byte(contractcheck.ReadRepoFile(t, root, "lycaon-den/package.json")), &packageJSON))
	contractcheck.FailErr(t, "parse tauri.conf.json", json.Unmarshal([]byte(contractcheck.ReadRepoFile(t, root, "lycaon-den/src-tauri/tauri.conf.json")), &tauriJSON))
	macos := tauriJSON["bundle"].(map[string]any)["macOS"].(map[string]any)
	if packageJSON["version"] != metadata.ProductVersion ||
		tauriJSON["version"] != metadata.NativeVersion ||
		macos["bundleVersion"] != metadata.MacOSBundleVersion {
		t.Fatalf("version projections drifted: package=%v tauri=%v bundle=%v metadata=%+v",
			packageJSON["version"], tauriJSON["version"], macos["bundleVersion"], metadata)
	}
}
