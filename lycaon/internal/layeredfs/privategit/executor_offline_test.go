package privategit

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// egressGitSubcommands lists every single-word git subcommand the command catalog declares egress for.
func egressGitSubcommands(t *testing.T) []string {
	t.Helper()
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "read command catalog", err)
	var out []string
	for _, command := range catalog.Commands {
		words := strings.Fields(command.Name)
		if command.Family != "git" || len(words) != 2 {
			continue
		}
		for _, effect := range command.Effects {
			effects, err := effect.CommandEffects(nil)
			if err == nil && slices.Contains(effects.Classes(), toolcontract.CommandNetworkEgress) {
				out = append(out, words[1])
				break
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("command catalog declares no git subcommand with egress")
	}
	return out
}

func TestGitExecutorReachesNoRemote(t *testing.T) {
	t.Parallel()
	fix := buildRichRepoFixture(t)
	mgr := newTestManager(t, fix.tmpDir)
	newMountedViewWithManager(t, mgr, "view-offline", fix.trunkDir)
	exec := NewGitExecutor(mgr, "view-offline")

	remote := filepath.Join(t.TempDir(), "remote.git")
	gittest.Run(t, fix.tmpDir, "clone", "--bare", "--no-local", fix.trunkDir, remote)
	for _, sub := range egressGitSubcommands(t) {
		// The same command reaches the remote from an ordinary clone.
		control := t.TempDir()
		gittest.Run(t, control, "clone", "--no-local", remote, "work")
		if out, code, err := gitexec.Run(t.Context(), filepath.Join(control, "work"), []string{sub, remote}, gitexec.Opts{Profile: gitexec.ProfileHermetic}); err != nil || code != 0 {
			t.Fatalf("control git %s against a local remote failed (exit %d, %v): %s", sub, code, err, out)
		}
		if _, err := exec.Run(t.Context(), ".", sub, remote); err == nil {
			t.Fatalf("private git executor ran git %s against a remote", sub)
		}
	}
	if _, err := exec.Run(t.Context(), ".", "rev-parse", "HEAD"); err != nil {
		t.Fatalf("private git executor refused a local operation: %v", err)
	}
}
