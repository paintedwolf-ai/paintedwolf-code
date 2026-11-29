package confine_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReviewedAncestorGrantProtectsStateAndAllowsOrdinaryWrites(t *testing.T) {
	self := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	home := fspath.CanonicalPath(t.TempDir())
	config := filepath.Join(home, ".config")
	state := filepath.Join(config, "paintedwolf")
	t.Setenv("HOME", home)
	t.Setenv("LYCAON_CONFIG_DIR", state)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	testutil.FailErr(t, "create synthetic state", os.MkdirAll(state, 0o700))
	protected := filepath.Join(state, "authority")
	testutil.FailErr(t, "seed synthetic state", os.WriteFile(protected, []byte("original"), 0o600))

	c := confine.Confinement{Network: confine.NetworkDeny, GrantedWriteRoots: []string{home}}
	lease, err := confine.BindAction(&c, confine.EgressCommand{
		SessionID: "reviewed-ancestor", ToolName: "command", CommandLine: "filesystem fixture",
	})
	testutil.FailErr(t, "bind reviewed root", err)
	t.Cleanup(func() { lease.Close(t.Context()) })
	script := `set -eu
		home=$1
		config=$2
		state=$3
		mkdir "$config/other-app"
		printf ordinary > "$config/other-app/settings"
		chmod 700 "$config"
		if mv "$config" "$home/moved"; then exit 91; fi
		if printf changed > "$state"; then exit 92; fi
		if cat "$state"; then exit 93; fi
	`
	cmd, cleanup, err := confine.Command(t.Context(), self, "/bin/sh",
		[]string{"-c", script, "reviewed-ancestor", home, config, protected}, c)
	testutil.FailErr(t, "build confined fixture command", err)
	out, err := cmd.CombinedOutput()
	cleanup()
	if err != nil {
		t.Fatalf("run confined fixture: %v\n%s", err, out)
	}

	refusals := lease.SettledRefusals(t.Context())
	if got, ok := findRefusal(refusals, "file-write-unlink", config); !ok || got.Layer != confine.FloorControlPlane {
		t.Fatalf("rename refusal = %+v, all reports: %+v", got, refusals)
	}
	for path, want := range map[string]string{protected: "original", filepath.Join(config, "other-app", "settings"): "ordinary"} {
		body, err := os.ReadFile(path)
		testutil.FailErr(t, "read fixture effect", err)
		if string(body) != want {
			t.Errorf("%s contains %q, want %q", path, body, want)
		}
	}
}
