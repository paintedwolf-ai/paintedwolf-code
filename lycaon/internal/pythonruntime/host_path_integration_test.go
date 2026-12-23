package pythonruntime

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHostSpelledMountsActivationAndTimesBothEngines(t *testing.T) {
	imageDir := strings.TrimSpace(os.Getenv("PW_PORTABLE_PYTHON_IMAGE_DIR"))
	if imageDir == "" {
		t.Skip("PW_PORTABLE_PYTHON_IMAGE_DIR not set")
	}
	manifest, err := LoadImageManifest(filepath.Join(imageDir, "image-manifest.json"))
	if err != nil {
		t.Fatalf("load image manifest: %v", err)
	}

	backends := []BackendKind{BackendWazeroCompiler}
	if strings.TrimSpace(os.Getenv(EnvEngineDir)) != "" {
		backends = append([]BackendKind{BackendNativeAOT}, backends...)
	}

	for _, backend := range backends {
		t.Run(string(backend), func(t *testing.T) {
			cfg := RuntimeConfig{
				Backend:             backend,
				EngineDir:           strings.TrimSpace(os.Getenv(EnvEngineDir)),
				ImageDir:            imageDir,
				Manifest:            manifest,
				UseTrustedBootstrap: true,
				ScratchRoot:         t.TempDir(),
				Clock:               NewSystemClock(),
				Entropy:             CryptoEntropy{},
			}
			rt, err := NewVerifiedRuntime(context.Background(), cfg)
			if err != nil {
				t.Fatalf("NewVerifiedRuntime(%s): %v", backend, err)
			}
			t.Cleanup(func() { _ = rt.Close(context.Background()) })

			t.Run("slash_root_shadowing_and_post_activation", func(t *testing.T) {
				verifySlashRootShadowing(t, rt, backend)
			})
			t.Run("host_paths_parent_eperm_and_confined_temp_utime_copy2", func(t *testing.T) {
				verifyHostPathsAndConfinedTemp(t, rt, backend)
			})
			t.Run("admitted /tmp and slash mounts independent of disposable private temp and concurrent lease", func(t *testing.T) {
				verifyAdmittedTmpAndSlashDualMount(t, rt, backend)
			})
		})
	}
}

func verifySlashRootShadowing(t *testing.T, rt Runtime, backend BackendKind) {
	t.Helper()
	gate := NewViewGate()
	// Place shadowing project modules at "/" to prove trusted
	// bootstrap loads only from verified image roots before activation.
	ws := newMemWorkspaceAdapter(map[string][]byte{
		"json.py":   []byte("raise RuntimeError('shadowed json loaded during bootstrap')\n"),
		"yaml.py":   []byte("raise RuntimeError('shadowed yaml loaded during bootstrap')\n"),
		"hello.txt": []byte("from-slash-root"),
	})
	var stdout, stderr bytes.Buffer
	res, err := rt.Execute(context.Background(), Invocation{
		ExecutionID: "slash-shadow-" + string(backend),
		Mode:        ModeCode,
		CWD:         "/",
		Code: `import os
assert os.getcwd() == "/", os.getcwd()
assert open("/hello.txt").read() == "from-slash-root"
assert "hello.txt" in os.listdir("/")
# Re-opening activate after activation must fail.
try:
    open("/.pw_http/activate", "rb")
    raise AssertionError("second activate open succeeded")
except PermissionError:
    pass
print("slash-ok")
`,
		Mounts: []MountSpec{{
			GuestPath: "/",
			Namespace: NamespaceWorkspace,
			RootID:    "slash",
			Adapter:   ws,
		}},
		ViewGate: gate,
		Limits:   ResourceLimits{Timeout: 60 * time.Second},
		Stdout:   &stdout,
		Stderr:   &stderr,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !gate.Active() || res.ExitCode != 0 || !res.CleanCompletion || strings.TrimSpace(stdout.String()) != "slash-ok" {
		t.Fatalf("slash run failed: active=%v exit=%d clean=%v stdout=%q stderr=%q", gate.Active(), res.ExitCode, res.CleanCompletion, stdout.String(), stderr.String())
	}
}

func verifyHostPathsAndConfinedTemp(t *testing.T, rt Runtime, backend BackendKind) {
	t.Helper()
	base := t.TempDir()
	projPath := filepath.ToSlash(filepath.Join(base, "project"))
	sibPath := filepath.ToSlash(filepath.Join(base, "sibling"))
	sharedTmp := filepath.Join(base, "shared-tmp")
	if err := os.MkdirAll(sharedTmp, 0o700); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(sharedTmp, "one.txt"), []byte("alpha"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := os.WriteFile(filepath.Join(sharedTmp, "two.txt"), []byte("beta"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	ctfs, err := NewConfinedTempFS(sharedTmp, false, nil)
	testutil.FailErr(t, "NewConfinedTempFS failed", err)
	defer func() { _ = ctfs.Close() }()

	projWS := newMemWorkspaceAdapter(map[string][]byte{"note.txt": []byte("proj-note")})
	sibWS := newMemWorkspaceAdapter(map[string][]byte{"data.txt": []byte("sib-data")})

	var stdout, stderr bytes.Buffer
	res, err := rt.Execute(context.Background(), Invocation{
		ExecutionID: "host-paths-" + string(backend),
		Mode:        ModeCode,
		CWD:         projPath,
		Env: map[string]string{
			"PROJ": projPath,
			"SIB":  sibPath,
		},
		Code: `import errno, os, shutil
assert os.getcwd() == os.environ["PROJ"], os.getcwd()
assert open("note.txt").read() == "proj-note"
assert open(os.path.join(os.environ["SIB"], "data.txt")).read() == "sib-data"
# Raw parent traversal above preopen must fail with EPERM.
try:
    os.open("../sibling/data.txt", os.O_RDONLY)
    raise AssertionError("parent traversal should have failed")
except OSError as e:
    assert e.errno == errno.EPERM, f"got errno {e.errno}, want EPERM ({errno.EPERM})"
# Normalized absolute path to sibling succeeds.
norm_sib = os.path.normpath(os.path.join(os.environ["PROJ"], "../sibling/data.txt"))
assert open(norm_sib).read() == "sib-data"
# Confined temp: distinct dev/ino, copy2 overwrite, and utime.
tmp = os.environ["TMPDIR"]
assert os.environ["TMP"] == tmp and os.environ["TEMP"] == tmp
one = os.path.join(tmp, "one.txt")
two = os.path.join(tmp, "two.txt")
assert not os.path.samefile(one, two)
assert os.path.samefile(one, one)
shutil.copy2(one, two)
assert open(two).read() == "alpha"
os.utime(one, ns=(1700000000_000000000, 1700000100_000000000))
st = os.stat(one)
assert int(st.st_mtime) == 1700000100, st.st_mtime
print("host-paths-ok")
`,
		Mounts: []MountSpec{
			{GuestPath: projPath, Namespace: NamespaceWorkspace, RootID: "proj", Adapter: projWS},
			{GuestPath: sibPath, Namespace: NamespaceWorkspace, RootID: "sib", Adapter: sibWS},
		},
		TempGuestPath: filepath.ToSlash(sharedTmp),
		TempHostFS:    ctfs,
		Limits:        ResourceLimits{Timeout: 60 * time.Second},
		Stdout:        &stdout,
		Stderr:        &stderr,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.ExitCode != 0 || !res.CleanCompletion || strings.TrimSpace(stdout.String()) != "host-paths-ok" {
		t.Fatalf("host-paths run failed: exit=%d clean=%v stdout=%q stderr=%q", res.ExitCode, res.CleanCompletion, stdout.String(), stderr.String())
	}
}

func verifyAdmittedTmpAndSlashDualMount(t *testing.T, rt Runtime, backend BackendKind) {
	t.Helper()
	tmpWS := newMemWorkspaceAdapter(map[string][]byte{"admitted.txt": []byte("from-admitted-tmp")})
	slashWS := newMemWorkspaceAdapter(map[string][]byte{"root_marker.txt": []byte("from-slash-root")})

	runOne := func(id string) error {
		var out, errBuf bytes.Buffer
		res, err := rt.Execute(context.Background(), Invocation{
			ExecutionID: id,
			Mode:        ModeCode,
			CWD:         "/tmp",
			Code: `import os
assert open("/tmp/admitted.txt").read() == "from-admitted-tmp"
assert open("/root_marker.txt").read() == "from-slash-root"
td = os.environ["TMPDIR"]
assert td != "/tmp", f"private temp must not mount over /tmp: {td}"
p = os.path.join(td, "priv.txt")
open(p, "w").write("private-ok")
assert open(p).read() == "private-ok"
print("dual-mount-ok")
`,
			Mounts: []MountSpec{
				{GuestPath: "/tmp", Namespace: NamespaceWorkspace, RootID: "tmp-root", Adapter: tmpWS},
				{GuestPath: "/", Namespace: NamespaceWorkspace, RootID: "slash-root", Adapter: slashWS},
			},
			Limits: ResourceLimits{Timeout: 60 * time.Second},
			Stdout: &out,
			Stderr: &errBuf,
		})
		if err != nil {
			return err
		}
		if res.ExitCode != 0 || !res.CleanCompletion || strings.TrimSpace(out.String()) != "dual-mount-ok" {
			return os.ErrInvalid
		}
		return nil
	}

	errCh := make(chan error, 2)
	go func() { errCh <- runOne("exec-concurrent-1-" + string(backend)) }()
	go func() { errCh <- runOne("exec-concurrent-2-" + string(backend)) }()
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent dual-mount execution failed: %v", err)
		}
	}
}
