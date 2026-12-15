//go:build integration && (darwin || linux)

package installed_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
)

// TestInstalledSessionDatabase uses the staged guest without environment
// overrides in the launched process. Only the credential provider is isolated.
// The shipping executable's diagnostics remain the package owner's check.
func TestInstalledSessionDatabase(t *testing.T) {
	if testing.Short() || os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" {
		t.Skip("requires the native qualification lane")
	}
	module := configlayout.FindModuleRoot()
	repo := filepath.Dir(module)
	root := t.TempDir()
	run := func(dir, name string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), name, args...)
		cmd.Dir = dir
		var diagnostics strings.Builder
		cmd.Stderr = &diagnostics
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v\n%s\n%s", name, err, diagnostics.String(), out)
		}
		return strings.TrimSpace(string(out))
	}
	payload := os.Getenv("PW_QUAL_ENGINE_ROOT")
	if payload == "" {
		payload = filepath.Join(root, "engine-root")
		run(repo, "bash", "scripts/portable-python/stage-bundled.sh", "--root", payload)
	}
	artifact := func(mode string, args ...string) string {
		return run(module, "go", append([]string{"run", "./cmd/portable-python-artifact", "-mode", mode}, args...)...)
	}
	identity := artifact("identity")
	if identity == "" {
		t.Fatal("missing native engine identity")
	}
	artifact("verify-bundle", "-root", payload, "-build-identity", identity)
	exe := filepath.Join(root, "pw")
	run(module, "go", "build", "-tags=paintedwolf_release,paintedwolf_performance",
		"-ldflags=-X github.com/lycaon/lycaon/internal/pythonruntime.engineBuildIdentityBase64="+identity,
		"-o", exe, "./cmd/lycaon")
	probe := filepath.Join(module, "test", "smoke", "testdata", "database", "installed.py")
	t.Logf("%s/%s %s", runtime.GOOS, runtime.GOARCH, run(repo, "python3", "-B", probe, exe, payload))
}
