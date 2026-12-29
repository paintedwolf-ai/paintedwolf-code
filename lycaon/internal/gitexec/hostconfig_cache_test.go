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
	cfg := "[user]\n\tname = Ada Lovelace\n\temail = ada@example.com\n"
	testutil.FailErr(t, "write .gitconfig", os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(cfg), 0o600))

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	first := HostCommitIdentity(canceledCtx)
	if first.Name != "" || first.Email != "" {
		t.Fatalf("canceled query unexpectedly returned %+v", first)
	}

	second := HostCommitIdentity(t.Context())
	if second.Name != "Ada Lovelace" || second.Email != "ada@example.com" {
		t.Fatalf("second query after canceled read = %+v, want Ada Lovelace <ada@example.com>", second)
	}
}
