package gitexec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitengine"
	"github.com/lycaon/lycaon/internal/testutil"
)

func useBundledGit(t *testing.T) string {
	t.Helper()
	bin := bundledGitBinary(t)
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir()) // isolate ~/.gitconfig
	return bin
}

func bundledGitBinary(t *testing.T) string {
	t.Helper()
	bin := gitengine.BundledBinary(filepath.Join(testutil.CheckoutRoot(t), "lycaon-den", "src-tauri", "engine-root"))
	if bin == "" {
		t.Skip("bundled git missing — run ./task gitengine:fetch")
	}
	return bin
}

func bundledGitLFSBinary(t *testing.T) string {
	t.Helper()
	git := bundledGitBinary(t)
	layout, err := gitengine.PinnedLayout()
	testutil.FailErr(t, "read pinned layout", err)
	return filepath.Join(layout.Root(git), filepath.FromSlash(layout.LFS))
}

func initRepo(t *testing.T, dir string) {
	e := productionExecution()
	t.Helper()
	out, code, err := e.run(t.Context(), dir, []string{"init"}, Opts{}, nil)
	if err != nil || code != 0 {
		t.Fatalf("git init: err=%v code=%d out=%s", err, code, out)
	}
}

func writeFile(t *testing.T, dir, rel, body string) {
	t.Helper()
	path := filepath.Join(dir, rel)
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write", os.WriteFile(path, []byte(body), 0o644))
}

func commitWithIdentity(t *testing.T, dir, msg string) {
	e := productionExecution()
	t.Helper()
	out, code, err := e.run(t.Context(), dir, []string{"add", "-A"}, Opts{}, nil)
	if err != nil || code != 0 {
		t.Fatalf("git add: err=%v code=%d out=%s", err, code, out)
	}
	out, code, err = e.run(t.Context(), dir, []string{"commit", "-m", msg}, Opts{
		Identity: &Identity{Name: "Test User", Email: "test@example.com"},
	}, nil)
	if err != nil || code != 0 {
		t.Fatalf("git commit: err=%v code=%d out=%s", err, code, out)
	}
}

func fileSHA(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read "+path, err)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write hook", os.WriteFile(path, []byte(body), 0o755))
}

func TestNeutralizePrefixOrder(t *testing.T) {
	e := productionExecution()
	useBundledGit(t)

	prefix, err := e.neutralizeArgs(defaultSSHCommand)
	testutil.FailErr(t, "neutralizeArgs", err)
	if len(prefix) != len(neutralizePrefixKeys)*2 {
		t.Fatalf("prefix len=%d, want %d", len(prefix), len(neutralizePrefixKeys)*2)
	}
	for i, key := range neutralizePrefixKeys {
		if prefix[i*2] != "-c" {
			t.Fatalf("prefix[%d]=%q, want -c", i*2, prefix[i*2])
		}
		got := prefix[i*2+1]
		if !strings.HasPrefix(got, key+"=") {
			t.Fatalf("prefix entry %d = %q, want key %s=", i, got, key)
		}
	}

	argv, _, err := e.buildArgv(t.Context(), t.TempDir(), Opts{
		ExtraConfig: []string{"foo.bar=baz", "a.b=c"},
	}, []string{"status", "--porcelain"})
	testutil.FailErr(t, "buildArgv", err)

	wantTail := append(e.lfsFilterArgs(), "-c", "foo.bar=baz", "-c", "a.b=c", "status", "--porcelain")
	gotTail := argv[len(prefix):]
	if strings.Join(gotTail, "\x00") != strings.Join(wantTail, "\x00") {
		t.Fatalf("argv after prefix =\n%q\nwant\n%q", gotTail, wantTail)
	}
	if argv[0] != "-c" || !strings.HasPrefix(argv[1], "core.hooksPath=") {
		t.Fatal("caller args must not precede neutralization prefix")
	}
}

func TestLFSFilterPrefixWhenPresent(t *testing.T) {
	e := productionExecution()
	useBundledGit(t)
	lfs := bundledGitLFSBinary(t)
	st, err := os.Stat(lfs)
	if err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
		t.Skip("bundled git-lfs missing — run ./task gitengine:fetch")
	}
	e.lfsPath = func() (string, error) { return lfs, nil }

	args := e.lfsFilterArgs()
	if len(args) != 8 {
		t.Fatalf("lfsFilterArgs len=%d, want 8", len(args))
	}
	// Filter values are command lines and may contain spaces.
	q := "'" + lfs + "'"
	want := []string{
		"filter.lfs.clean=" + q + " clean -- %f",
		"filter.lfs.smudge=" + q + " smudge -- %f",
		"filter.lfs.process=" + q + " filter-process",
		"filter.lfs.required=true",
	}
	for i, w := range want {
		if args[i*2] != "-c" || args[i*2+1] != w {
			t.Fatalf("lfsFilterArgs[%d]=%q %q, want -c %q", i, args[i*2], args[i*2+1], w)
		}
	}

	argv, _, err := e.buildArgv(t.Context(), t.TempDir(), Opts{}, []string{"status"})
	testutil.FailErr(t, "buildArgv", err)
	prefix, err := e.neutralizeArgs(defaultSSHCommand)
	testutil.FailErr(t, "neutralizeArgs", err)
	got := argv[len(prefix) : len(prefix)+len(args)]
	if strings.Join(got, "\x00") != strings.Join(args, "\x00") {
		t.Fatalf("LFS filters must follow neutralize prefix:\ngot %q\nwant %q", got, args)
	}
}

// Every pinned platform's toolchain environment follows its declared layout.
func TestToolchainEnvironmentFollowsEachPinnedLayout(t *testing.T) {
	t.Parallel()
	layouts, err := gitengine.DeclaredLayouts()
	testutil.FailErr(t, "read pinned layouts", err)
	root := filepath.Join("root", "engine")
	const hostPath = "host-path"
	for platform, layout := range layouts {
		if len(layout.RuntimePath) == 0 {
			t.Errorf("%s layout must declare runtime_path so pinned child helpers precede host PATH", platform)
		}
		if platform == "windows-amd64" {
			if !slices.Equal(layout.RuntimePath, []string{"mingw64/bin", "usr/bin"}) {
				t.Errorf("%s runtime_path = %q, want [mingw64/bin usr/bin]", platform, layout.RuntimePath)
			}
		} else if !slices.Equal(layout.RuntimePath, []string{"bin"}) {
			t.Errorf("%s runtime_path = %q, want [bin]", platform, layout.RuntimePath)
		}
		bin := filepath.Join(root, filepath.FromSlash(layout.Git))
		env := toolchainEnvFor(bin, layout, hostPath)
		var dirs []string
		for _, dir := range layout.RuntimePath {
			dirs = append(dirs, filepath.Join(root, filepath.FromSlash(dir)))
		}
		want := []string{
			"GIT_EXEC_PATH=" + filepath.Join(root, filepath.FromSlash(layout.ExecPath)),
			"PATH=" + strings.Join(append(slices.Clone(dirs), hostPath), string(filepath.ListSeparator)),
		}
		if !slices.Equal(env, want) {
			t.Errorf("%s toolchain env = %q, want %q", platform, env, want)
		}
		emptyEnv := toolchainEnvFor(bin, layout, "")
		wantEmpty := []string{
			"GIT_EXEC_PATH=" + filepath.Join(root, filepath.FromSlash(layout.ExecPath)),
			"PATH=" + strings.Join(dirs, string(filepath.ListSeparator)),
		}
		if !slices.Equal(emptyEnv, wantEmpty) {
			t.Errorf("%s empty-PATH toolchain env = %q, want %q", platform, emptyEnv, wantEmpty)
		}
	}
}

func TestPinnedGitChildSelectionIgnoresSentinelPathGit(t *testing.T) {
	bin := useBundledGit(t)
	layout, err := gitengine.PinnedLayout()
	testutil.FailErr(t, "read pinned layout", err)
	lfsBin := bundledGitLFSBinary(t)
	if st, err := os.Stat(lfsBin); err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
		t.Fatalf("bundled git-lfs missing or not executable at %q (err=%v) — run ./task gitengine:fetch", lfsBin, err)
	}

	sentinelDir := t.TempDir()
	sentinelLog := filepath.Join(t.TempDir(), "sentinel.log")
	writeExecutable(t, filepath.Join(sentinelDir, "git"), fmt.Sprintf("#!/bin/sh\necho \"git $*\" >> %q\nexit 99\n", sentinelLog))
	writeExecutable(t, filepath.Join(sentinelDir, "git-lfs"), fmt.Sprintf("#!/bin/sh\necho \"git-lfs $*\" >> %q\nexit 98\n", sentinelLog))
	sentinelPath := sentinelDir + string(filepath.ListSeparator) + "/usr/bin:/bin"
	t.Setenv("PATH", sentinelPath)
	if got := exec.EffectivePathValue(); got != sentinelPath {
		t.Fatalf("EffectivePathValue() = %q, want %q", got, sentinelPath)
	}

	dir := t.TempDir()
	initRepo(t, dir)

	// Before control: without runtime_path, pinned Git / Git LFS child lookups on PATH hit the sentinel.
	beforeLayout := layout
	beforeLayout.RuntimePath = nil
	beforeEnv := toolchainEnvFor(bin, beforeLayout, exec.EffectivePathValue())
	_, beforeLFSCode, err := exec.Run(t.Context(), bin, []string{"lfs", "version"}, exec.ExecOpts{
		Launch:    exec.HostLaunch("git-before-control"),
		Dir:       dir,
		AppendEnv: beforeEnv,
	})
	testutil.FailErr(t, "before control git lfs version", err)
	if beforeLFSCode != 98 {
		t.Fatalf("before control git lfs version code = %d, want 98 (sentinel git-lfs)", beforeLFSCode)
	}
	_, _, err = exec.Run(t.Context(), lfsBin, []string{"env"}, exec.ExecOpts{
		Launch:    exec.HostLaunch("git-lfs-before-control"),
		Dir:       dir,
		AppendEnv: beforeEnv,
	})
	testutil.FailErr(t, "before control git-lfs env", err)
	beforeRaw, err := os.ReadFile(sentinelLog)
	testutil.FailErr(t, "read before-control sentinel log", err)
	if !strings.Contains(string(beforeRaw), "git-lfs version") || !strings.Contains(string(beforeRaw), "git ") {
		t.Fatalf("before-control sentinel log = %q, want both git-lfs and git invocations", beforeRaw)
	}
	testutil.FailErr(t, "clear sentinel log after before control", os.Remove(sentinelLog))

	writeFile(t, dir, "shared.txt", "base\n")
	writeFile(t, dir, "dirty.txt", "clean\n")
	commitWithIdentity(t, dir, "base")

	e := productionExecution()
	out, code, err := e.run(t.Context(), dir, []string{"checkout", "-b", "topic"}, Opts{}, nil)
	if err != nil || code != 0 {
		t.Fatalf("checkout -b topic: err=%v code=%d out=%s", err, code, out)
	}
	writeFile(t, dir, "shared.txt", "topic\n")
	commitWithIdentity(t, dir, "topic")

	out, code, err = e.run(t.Context(), dir, []string{"checkout", "-"}, Opts{}, nil)
	if err != nil || code != 0 {
		t.Fatalf("checkout back: err=%v code=%d out=%s", err, code, out)
	}
	writeFile(t, dir, "shared.txt", "main\n")
	commitWithIdentity(t, dir, "main")

	// After: dirty tracked file + conflicting merge with --autostash spawns child `git stash create`.
	id := &Identity{Name: "Test User", Email: "test@example.com"}
	writeFile(t, dir, "dirty.txt", "local-edit\n")
	mergeOut, mergeCode, err := e.run(t.Context(), dir, []string{"merge", "--autostash", "--no-ff", "-m", "Merge conflict", "topic"}, Opts{Identity: id}, nil)
	testutil.FailErr(t, "merge --autostash (abort flow)", err)
	if mergeCode != 1 {
		t.Fatalf("merge --autostash code = %d, want 1 (conflict); out=%s", mergeCode, mergeOut)
	}

	// Abort restores dirty worktree without touching host/sentinel git.
	abortOut, abortCode, err := e.run(t.Context(), dir, []string{"merge", "--abort"}, Opts{}, nil)
	testutil.FailErr(t, "merge --abort", err)
	if abortCode != 0 {
		t.Fatalf("merge --abort code = %d, want 0; out=%s", abortCode, abortOut)
	}
	gotDirty, err := os.ReadFile(filepath.Join(dir, "dirty.txt"))
	testutil.FailErr(t, "read dirty.txt after abort", err)
	if string(gotDirty) != "local-edit\n" {
		t.Fatalf("dirty.txt after abort = %q, want %q", gotDirty, "local-edit\n")
	}

	// Continue flow: re-trigger conflict with --autostash, resolve, and finish via merge --continue.
	mergeOut, mergeCode, err = e.run(t.Context(), dir, []string{"merge", "--autostash", "--no-ff", "-m", "Merge conflict", "topic"}, Opts{Identity: id}, nil)
	testutil.FailErr(t, "merge --autostash (continue flow)", err)
	if mergeCode != 1 {
		t.Fatalf("second merge --autostash code = %d, want 1 (conflict); out=%s", mergeCode, mergeOut)
	}
	writeFile(t, dir, "shared.txt", "resolved\n")
	addOut, addCode, err := e.run(t.Context(), dir, []string{"add", "shared.txt"}, Opts{}, nil)
	if err != nil || addCode != 0 {
		t.Fatalf("git add shared.txt: err=%v code=%d out=%s", err, addCode, addOut)
	}
	contOut, contCode, err := e.run(t.Context(), dir, []string{"merge", "--continue"}, Opts{
		Identity:    id,
		ExtraConfig: []string{"core.editor=true"},
	}, nil)
	testutil.FailErr(t, "merge --continue", err)
	if contCode != 0 {
		t.Fatalf("merge --continue code = %d, want 0; out=%s", contCode, contOut)
	}
	gotShared, err := os.ReadFile(filepath.Join(dir, "shared.txt"))
	testutil.FailErr(t, "read shared.txt after continue", err)
	if string(gotShared) != "resolved\n" {
		t.Fatalf("shared.txt after continue = %q, want %q", gotShared, "resolved\n")
	}
	gotDirty, err = os.ReadFile(filepath.Join(dir, "dirty.txt"))
	testutil.FailErr(t, "read dirty.txt after continue", err)
	if string(gotDirty) != "local-edit\n" {
		t.Fatalf("dirty.txt after continue = %q, want %q", gotDirty, "local-edit\n")
	}

	// Dashed `git lfs version` and `git lfs env` (which spawns child `git` via PATH) must use the pinned bundle.
	lfsOut, lfsCode, err := e.run(t.Context(), dir, []string{"lfs", "version"}, Opts{}, nil)
	testutil.FailErr(t, "git lfs version", err)
	if lfsCode != 0 || !strings.Contains(string(lfsOut), "git-lfs/") {
		t.Fatalf("git lfs version: code=%d out=%s", lfsCode, lfsOut)
	}
	lfsEnvOut, lfsEnvCode, err := e.run(t.Context(), dir, []string{"lfs", "env"}, Opts{}, nil)
	testutil.FailErr(t, "git lfs env", err)
	if lfsEnvCode != 0 || !strings.Contains(string(lfsEnvOut), "git version ") {
		t.Fatalf("git lfs env: code=%d out=%s", lfsEnvCode, lfsEnvOut)
	}

	if raw, err := os.ReadFile(sentinelLog); err == nil {
		t.Fatalf("sentinel PATH binary was invoked:\n%s", raw)
	} else if !errors.Is(err, os.ErrNotExist) {
		testutil.FailErr(t, "stat sentinel log", err)
	}
}

func TestGitNeedingTheHostBundleTrustsTheFirstReadableOne(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.crt")
	directory := filepath.Join(dir, "certs")
	testutil.FailErr(t, "mkdir", os.Mkdir(directory, 0o755))
	unreadable := filepath.Join(dir, "unreadable.crt")
	testutil.FailErr(t, "write", os.WriteFile(unreadable, []byte("x"), 0o000))
	bundle := filepath.Join(dir, "tls-ca-bundle.pem")
	testutil.FailErr(t, "write", os.WriteFile(bundle, []byte("x"), 0o644))
	later := filepath.Join(dir, "cert.pem")
	testutil.FailErr(t, "write", os.WriteFile(later, []byte("x"), 0o644))

	candidates := []string{missing, directory, bundle, later}
	if os.Geteuid() != 0 {
		candidates = []string{missing, directory, unreadable, bundle, later}
	}
	for _, profile := range []Profile{ProfileNetwork, ProfileHermetic} {
		env, err := hostTrustEnvFrom(true, profile, candidates)
		if err != nil || len(env) != 1 || env[0] != "GIT_SSL_CAINFO="+bundle {
			t.Fatalf("profile %v trust env = %q, %v; want %s", profile, env, err, bundle)
		}
	}

	none := []string{missing, directory}
	var unavailable *CABundleUnavailableError
	if _, err := hostTrustEnvFrom(true, ProfileNetwork, none); !errors.As(err, &unavailable) || !slices.Equal(unavailable.Searched, none) {
		t.Fatalf("network invocation without a bundle = %v", err)
	}
	if env, err := hostTrustEnvFrom(true, ProfileHermetic, none); err != nil || len(env) != 0 {
		t.Fatalf("local invocation without a bundle = %q, %v", env, err)
	}
	if env, err := hostTrustEnvFrom(false, ProfileNetwork, none); err != nil || len(env) != 0 {
		t.Fatalf("trust env for a toolchain with its own store = %q, %v", env, err)
	}
	if !slices.Equal(hostCABundles[:2], []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt"}) || len(hostCABundles) != 6 {
		t.Fatalf("host CA search order = %q", hostCABundles)
	}
}

func TestLFSFilterOmittedWhenAbsent(t *testing.T) {
	e := productionExecution()
	useBundledGit(t)
	e.lfsPath = func() (string, error) {
		return "", &gitengine.UnavailableError{Reason: "missing"}
	}

	if got := e.lfsFilterArgs(); len(got) != 0 {
		t.Fatalf("lfsFilterArgs = %v, want nil when LFS absent", got)
	}
	argv, _, err := e.buildArgv(t.Context(), t.TempDir(), Opts{}, []string{"status"})
	testutil.FailErr(t, "buildArgv", err)
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "-c" && strings.HasPrefix(argv[i+1], "filter.lfs.") {
			t.Fatalf("absent LFS must omit filter.lfs.*: %v", argv)
		}
	}
}

func TestEngineUnavailablePropagates(t *testing.T) {
	e := productionExecution()
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	e.binaryPath = func() (string, error) {
		return "", &gitengine.UnavailableError{Reason: "missing"}
	}

	dir := t.TempDir()
	_, _, err := e.run(t.Context(), dir, []string{"status"}, Opts{}, nil)
	var ue *gitengine.UnavailableError
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v (%T), want *gitengine.UnavailableError", err, err)
	}
	if ue.Reason != "missing" {
		t.Fatalf("Reason = %q, want missing", ue.Reason)
	}
}

func TestNilHostConfig(t *testing.T) {
	e := productionExecution()
	useBundledGit(t)
	e.hostConfig = nil

	argv, _, err := e.buildArgv(t.Context(), t.TempDir(), Opts{
		Profile:   ProfileNetwork,
		RemoteURL: "https://example.com/repo.git",
	}, []string{"ls-remote", "https://example.com/repo.git"})
	testutil.FailErr(t, "buildArgv", err)
	// The reset entry must be the only helper.
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "-c" && strings.HasPrefix(argv[i+1], "credential.helper=") &&
			argv[i+1] != "credential.helper=" {
			t.Fatalf("nil host config must not inject a credential helper; got %v", argv)
		}
	}

	dir := t.TempDir()
	initRepo(t, dir)
	out, code, err := e.run(t.Context(), dir, []string{"status", "--porcelain"}, Opts{Profile: ProfileNetwork}, nil)
	if err != nil || code != 0 {
		t.Fatalf("status: err=%v code=%d out=%s", err, code, out)
	}
}

func TestIdentityFromEnv(t *testing.T) {
	e := productionExecution()
	useBundledGit(t)
	dir := t.TempDir()
	initRepo(t, dir)
	writeFile(t, dir, "a.txt", "hello\n")

	out, code, err := e.run(t.Context(), dir, []string{"add", "a.txt"}, Opts{}, nil)
	if err != nil || code != 0 {
		t.Fatalf("add: err=%v code=%d out=%s", err, code, out)
	}
	out, code, err = e.run(t.Context(), dir, []string{"commit", "-m", "init"}, Opts{
		Identity: &Identity{
			Name:      "Ada Lovelace",
			Email:     "ada@example.com",
			Timestamp: time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC),
		},
	}, nil)
	if err != nil || code != 0 {
		t.Fatalf("commit without configured identity: err=%v code=%d out=%s", err, code, out)
	}
	out, code, err = e.run(t.Context(), dir, []string{"log", "-1", "--format=%an <%ae>%n%aI%n%cI"}, Opts{}, nil)
	if err != nil || code != 0 {
		t.Fatalf("log: err=%v code=%d out=%s", err, code, out)
	}
	got := strings.TrimSpace(string(out))
	want := "Ada Lovelace <ada@example.com>\n2020-01-02T03:04:05Z\n2020-01-02T03:04:05Z"
	if got != want {
		t.Fatalf("identity = %q, want %q", got, want)
	}
}

func TestHooksDoNotRun(t *testing.T) {
	e := productionExecution()
	useBundledGit(t)
	dir := t.TempDir()
	initRepo(t, dir)

	sentinel := filepath.Join(dir, "hook-sentinel")
	hookBody := fmt.Sprintf("#!/bin/sh\necho ran >> %q\n", sentinel)
	writeExecutable(t, filepath.Join(dir, ".git", "hooks", "pre-commit"), hookBody)
	writeExecutable(t, filepath.Join(dir, ".git", "hooks", "post-checkout"), hookBody)

	writeFile(t, dir, "f.txt", "x\n")
	commitWithIdentity(t, dir, "c1")

	writeFile(t, dir, "f.txt", "y\n")
	commitWithIdentity(t, dir, "c2")
	out, code, err := e.run(t.Context(), dir, []string{"rev-parse", "HEAD~1"}, Opts{}, nil)
	if err != nil || code != 0 {
		t.Fatalf("rev-parse: err=%v code=%d out=%s", err, code, out)
	}
	sha := strings.TrimSpace(string(out))
	out, code, err = e.run(t.Context(), dir, []string{"checkout", sha}, Opts{}, nil)
	if err != nil || code != 0 {
		t.Fatalf("checkout: err=%v code=%d out=%s", err, code, out)
	}

	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		raw, _ := os.ReadFile(sentinel)
		t.Fatalf("hook sentinel appeared (%v): %s", err, raw)
	}
}

func TestRepoLocalHooksPathOverridden(t *testing.T) {
	useBundledGit(t)
	dir := t.TempDir()
	initRepo(t, dir)

	sentinel := filepath.Join(dir, "githooks-sentinel")
	hooksDir := filepath.Join(dir, ".githooks")
	writeExecutable(t, filepath.Join(hooksDir, "pre-commit"),
		fmt.Sprintf("#!/bin/sh\necho ran >> %q\n", sentinel))

	// Write the hostile value without invoking Git.
	cfgPath := filepath.Join(dir, ".git", "config")
	raw, err := os.ReadFile(cfgPath)
	testutil.FailErr(t, "read config", err)
	raw = append(raw, []byte("\n[core]\n\thooksPath = .githooks\n")...)
	testutil.FailErr(t, "write config", os.WriteFile(cfgPath, raw, 0o644))

	writeFile(t, dir, "f.txt", "x\n")
	commitWithIdentity(t, dir, "c1")

	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		raw, _ := os.ReadFile(sentinel)
		t.Fatalf("repo-local hooksPath hook ran: %s", raw)
	}
}

func TestPoisonedGlobalConfigInert(t *testing.T) {
	e := productionExecution()
	useBundledGit(t)

	home := t.TempDir()
	t.Setenv("HOME", home)
	poison := filepath.Join(home, ".gitconfig")
	testutil.FailErr(t, "write poisoned gitconfig", os.WriteFile(poison, []byte(`
[core]
	pager = false
[diff]
	external = /usr/bin/false
[filter "x"]
	clean = /usr/bin/false
[alias]
	st = "!echo poisoned-alias"
`), 0o644))

	clean := t.TempDir()
	poisoned := t.TempDir()
	for _, dir := range []string{clean, poisoned} {
		initRepo(t, dir)
		writeFile(t, dir, "a.txt", "same\n")
		commitWithIdentity(t, dir, "init")
	}

	ops := [][]string{
		{"status", "--porcelain", "-b"},
		{"log", "-1", "--format=%H%n%s"},
		{"diff", "HEAD"},
	}
	for _, args := range ops {
		a, codeA, errA := e.run(t.Context(), clean, args, Opts{}, nil)
		b, codeB, errB := e.run(t.Context(), poisoned, args, Opts{}, nil)
		if errA != nil || errB != nil || codeA != 0 || codeB != 0 {
			t.Fatalf("%v: clean(err=%v code=%d) poisoned(err=%v code=%d)", args, errA, codeA, errB, codeB)
		}
		if args[0] == "log" {
			// Commit hashes differ across repositories.
			sa := strings.SplitN(strings.TrimSpace(string(a)), "\n", 2)
			sb := strings.SplitN(strings.TrimSpace(string(b)), "\n", 2)
			if len(sa) < 2 || len(sb) < 2 || sa[1] != sb[1] {
				t.Fatalf("log subjects differ: %q vs %q", a, b)
			}
			continue
		}
		if string(a) != string(b) {
			t.Fatalf("%v output differs under poisoned global:\nclean=%q\npoisoned=%q", args, a, b)
		}
	}
}

func TestNoConfigMutation(t *testing.T) {
	e := productionExecution()
	useBundledGit(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	global := filepath.Join(home, ".gitconfig")
	testutil.FailErr(t, "seed global", os.WriteFile(global, []byte("[user]\n\tname = Keep\n"), 0o644))

	dir := t.TempDir()
	initRepo(t, dir)
	cfg := filepath.Join(dir, ".git", "config")
	beforeRepo := fileSHA(t, cfg)
	beforeGlobal := fileSHA(t, global)

	writeFile(t, dir, "a.txt", "1\n")
	commitWithIdentity(t, dir, "c1")
	out, code, err := e.run(t.Context(), dir, []string{"status"}, Opts{}, nil)
	if err != nil || code != 0 {
		t.Fatalf("status: err=%v code=%d out=%s", err, code, out)
	}
	out, code, err = e.run(t.Context(), dir, []string{"checkout", "-b", "topic"}, Opts{}, nil)
	if err != nil || code != 0 {
		t.Fatalf("checkout: err=%v code=%d out=%s", err, code, out)
	}

	if got := fileSHA(t, cfg); got != beforeRepo {
		t.Fatalf(".git/config mutated: before=%s after=%s", beforeRepo, got)
	}
	if got := fileSHA(t, global); got != beforeGlobal {
		t.Fatalf("~/.gitconfig mutated: before=%s after=%s", beforeGlobal, got)
	}
}

func TestExtProtocolDenied(t *testing.T) {
	e := productionExecution()
	useBundledGit(t)
	parent := t.TempDir()
	dest := filepath.Join(parent, "clone-dest")
	out, code, err := e.run(t.Context(), parent, []string{
		"clone", "ext::sh -c 'echo pwned >" + filepath.Join(parent, "pwned") + "'", dest,
	}, Opts{Profile: ProfileNetwork}, nil)
	if err != nil {
		return
	}
	if code == 0 {
		t.Fatalf("ext:: clone succeeded; out=%s", out)
	}
	if _, err := os.Stat(filepath.Join(parent, "pwned")); !os.IsNotExist(err) {
		t.Fatal("ext:: remote helper executed")
	}
}

func TestHostConfigInjectsHelper(t *testing.T) {
	e := productionExecution()
	useBundledGit(t)
	e.hostConfig = stubHostConfig{helper: "osxkeychain"}
	e.executablePath = func() (string, error) { return "/Applications/Painted Wolf Code.app/Contents/MacOS/pw", nil }

	argv, _, err := e.buildArgv(context.Background(), t.TempDir(), Opts{
		Profile:   ProfileNetwork,
		RemoteURL: "https://example.com/r.git",
	}, []string{"fetch"})
	testutil.FailErr(t, "buildArgv", err)
	found := false
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "-c" && argv[i+1] == "credential.helper=!'/Applications/Painted Wolf Code.app/Contents/MacOS/pw' git-credential-osxkeychain" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected credential.helper injection in %v", argv)
	}
}

func TestBuildEnvRestoresResolvedSSHAgentSocket(t *testing.T) {
	e := productionExecution()
	e.emptyHooksDir = func() (string, error) { return t.TempDir(), nil }
	e.agentSocket = func(context.Context) string { return "/private/tmp/launchd/agent.sock" }
	env, err := e.buildEnv(t.Context(), "/bundle/bin/git", Opts{Profile: ProfileNetwork}, false)
	testutil.FailErr(t, "buildEnv", err)
	found := false
	for _, entry := range env {
		if entry == "SSH_AUTH_SOCK=/private/tmp/launchd/agent.sock" {
			found = true
		}
	}
	if !found {
		t.Fatalf("SSH_AUTH_SOCK missing from %v", env)
	}
}

func TestBuildEnvPreservesLaunchPathOverride(t *testing.T) {
	e := productionExecution()
	e.emptyHooksDir = func() (string, error) { return t.TempDir(), nil }
	layout, err := gitengine.PinnedLayout()
	testutil.FailErr(t, "read pinned layout", err)
	root := filepath.Join(t.TempDir(), "engine")
	bin := filepath.Join(root, filepath.FromSlash(layout.Git))
	var runtimeDirs []string
	for _, dir := range layout.RuntimePath {
		runtimeDirs = append(runtimeDirs, filepath.Join(root, filepath.FromSlash(dir)))
	}
	prefix := strings.Join(runtimeDirs, string(filepath.ListSeparator))
	sep := string(filepath.ListSeparator)

	const ambient = "/ambient/first:/ambient/second"
	t.Setenv("PATH", ambient)

	pathOf := func(env []string) string {
		for _, entry := range env {
			if val, ok := strings.CutPrefix(entry, "PATH="); ok {
				return val
			}
		}
		return ""
	}

	reduced := "/custom/ssh" + sep + "/usr/bin"
	reducedCtx := WithAgentLaunch(t.Context(), AgentLaunch{
		Plan: exec.HostLaunch("git").WithExtraEnv("FOO=bar", "PATH="+reduced),
	})
	reducedEnv, err := e.buildEnv(reducedCtx, bin, Opts{}, false)
	testutil.FailErr(t, "buildEnv reduced PATH", err)
	if got, want := pathOf(reducedEnv), prefix+sep+reduced; got != want {
		t.Fatalf("reduced launch PATH = %q, want %q", got, want)
	}

	emptyCtx := WithAgentLaunch(t.Context(), AgentLaunch{
		Plan: exec.HostLaunch("git").WithExtraEnv("PATH="),
	})
	emptyEnv, err := e.buildEnv(emptyCtx, bin, Opts{}, false)
	testutil.FailErr(t, "buildEnv empty PATH", err)
	if got, want := pathOf(emptyEnv), prefix; got != want {
		t.Fatalf("empty launch PATH = %q, want %q (must not reintroduce ambient PATH)", got, want)
	}

	fallbackCtx := WithAgentLaunch(t.Context(), AgentLaunch{
		Plan: exec.HostLaunch("git").WithExtraEnv("FOO=bar"),
	})
	fallbackEnv, err := e.buildEnv(fallbackCtx, bin, Opts{}, false)
	testutil.FailErr(t, "buildEnv fallback PATH", err)
	if got, want := pathOf(fallbackEnv), prefix+sep+ambient; got != want {
		t.Fatalf("fallback launch PATH = %q, want %q", got, want)
	}
}

type stubHostConfig struct {
	helper string
	ssh    string
}

func (s stubHostConfig) HelperFor(context.Context, string) string        { return s.helper }
func (s stubHostConfig) SSHCommand(context.Context) string               { return s.ssh }
func (s stubHostConfig) SigningConfig(context.Context) HostSigningConfig { return HostSigningConfig{} }

func (e execution) buildArgv(ctx context.Context, cwd string, opts Opts, args []string) ([]string, networkFacts, error) {
	hostSigning, err := e.hostSigningEntries(ctx, opts)
	if err != nil {
		return nil, networkFacts{}, err
	}
	return e.buildArgvWithSigning(ctx, cwd, opts, args, hostSigning)
}
