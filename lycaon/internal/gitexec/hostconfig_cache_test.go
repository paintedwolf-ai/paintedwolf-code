package gitexec

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHostConfigQueryDoesNotCacheCanceledRead(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	t.Setenv("GIT_CONFIG_PARAMETERS", "")
	cfg := "[core]\n\tsshCommand = ssh -i /tmp/fixture_key\n"
	testutil.FailErr(t, "write .gitconfig", os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(cfg), 0o600))

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	resolver := hostConfigResolver{}
	first := resolver.SSHCommand(canceledCtx)
	if first != "" {
		t.Fatalf("canceled query unexpectedly returned %q", first)
	}

	second := resolver.SSHCommand(t.Context())
	if second != "ssh -i /tmp/fixture_key" {
		t.Fatalf("second query after canceled read = %q, want %q", second, "ssh -i /tmp/fixture_key")
	}
}
