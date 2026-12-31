//go:build darwin || linux

package git

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	lyexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	committingRepoEnv    = "PW_TEST_COMMITTING_REPO"
	committingRecordsEnv = "PW_TEST_COMMITTING_RECORDS"
)

var signedCommit = GitCommitOpts{Paths: []string{"kept.txt", "new.txt"}, Sign: true}

// TestCommittingAppProcess plays the app, not a test. Its companion never ends
// what the app leaves running.
func TestCommittingAppProcess(t *testing.T) {
	repo := os.Getenv(committingRepoEnv)
	if repo == "" {
		return
	}
	testutil.FailErr(t, "start companion", lyexec.StartReaper("/bin/sh", "-c", "cat >/dev/null"))
	err := commit(signedCommit)(t.Context(), changeScene{mgr: NewManagerAt(os.Getenv(committingRecordsEnv)), repo: repo})
	t.Fatalf("the commit ended by itself: %v", err)
}

// While the Git of an app that was ended by force still runs, the next start
// leaves its lock alone, and settles the commit once that Git has ended.
func TestTheNextStartWaitsForAGitThatOutlivedTheApp(t *testing.T) {
	t.Parallel()
	done := newChangeScene(t)
	dirty(t, done)
	unsigned := signedCommit
	unsigned.Sign = false
	testutil.FailErr(t, "commit undisturbed", commit(unsigned)(t.Context(), done))
	completed := done.state(t)

	s := newChangeScene(t)
	dirty(t, s)
	before := s.state(t)
	signer := setupEphemeralSSHSigner(t)
	held := filepath.Join(t.TempDir(), "passphrase")
	testutil.FailErr(t, "create pipe", unix.Mkfifo(held, 0o600))
	program := filepath.Join(t.TempDir(), "signer")
	testutil.FailErr(t, "write signer", os.WriteFile(program, []byte("#!/bin/sh\ncat '"+held+"' >/dev/null\nexec ssh-keygen \"$@\"\n"), 0o700))
	config, err := os.OpenFile(signer.globalConfig, os.O_APPEND|os.O_WRONLY, 0)
	testutil.FailErr(t, "open config", err)
	_, err = config.WriteString("[gpg \"ssh\"]\n\tprogram = " + program + "\n")
	testutil.FailErr(t, "write config", err)
	testutil.FailErr(t, "close config", config.Close())

	self, err := os.Executable()
	testutil.FailErr(t, "find this program", err)
	app := exec.CommandContext(t.Context(), self, "-test.run=^TestCommittingAppProcess$")
	app.Env = append(os.Environ(), committingRepoEnv+"="+s.repo, committingRecordsEnv+"="+s.mgr.lockRecords,
		"GIT_CONFIG_GLOBAL="+signer.globalConfig, "TMPDIR="+t.TempDir())
	var said bytes.Buffer
	app.Stdout, app.Stderr = &said, &said
	testutil.FailErr(t, "start app", app.Start())
	defer func() {
		_ = app.Process.Kill()
		_ = app.Wait()
		if t.Failed() {
			t.Logf("the app said %s", said.String())
		}
	}()
	// Without waiting it opens only once the signer reads from it.
	var passphrase *os.File
	testutil.WaitFor(t, "Git waits for its signer", func() bool {
		passphrase, err = os.OpenFile(held, os.O_WRONLY|unix.O_NONBLOCK, 0)
		return err == nil
	})
	defer func() { _ = passphrase.Close() }()

	records, err := filepath.Glob(filepath.Join(s.mgr.lockRecords, "*.json"))
	if err != nil || len(records) != 1 {
		t.Fatalf("records %q (%v), want one", records, err)
	}
	raw, err := os.ReadFile(records[0])
	testutil.FailErr(t, "read record", err)
	var claim indexClaim
	testutil.FailErr(t, "decode record", json.Unmarshal(raw, &claim))
	git, err := os.FindProcess(claim.Git.PID)
	testutil.FailErr(t, "find Git", err)
	defer func() { _ = git.Release() }()
	signalGit := func(sig os.Signal) error {
		if !claim.Git.Alive() {
			return os.ErrProcessDone
		}
		return git.Signal(sig)
	}
	// Held, it does not notice either that the app is gone.
	testutil.FailErr(t, "hold Git", signalGit(unix.SIGSTOP))
	defer func() { _ = signalGit(unix.SIGKILL) }()
	testutil.FailErr(t, "end app by force", app.Process.Kill())
	_ = app.Wait()

	settled := s.mgr.SettleIndexLocks(t.Context())
	if got, err := os.ReadFile(claim.lockPath()); err != nil || string(got) != claim.Token {
		t.Errorf("while Git runs its lock holds %q (%v), want %q", got, err, claim.Token)
	}
	var locked *IndexLockedError
	if err := commit(GitCommitOpts{})(t.Context(), s); !errors.As(err, &locked) || locked.Unfinished != claim.Git.PID {
		t.Errorf("a commit meanwhile ended with %v, want one that names process %d", err, claim.Git.PID)
	}
	testutil.FailErr(t, "give passphrase", passphrase.Close())
	testutil.FailErr(t, "let Git go on", signalGit(unix.SIGCONT))
	<-settled
	if got := s.state(t); got != before && got != completed {
		t.Errorf("the repository is\n%s\nneither unchanged\n%s\nnor complete\n%s", got, before, completed)
	}
	if left, err := os.ReadDir(s.mgr.lockRecords); err != nil || len(left) != 0 {
		t.Errorf("records left %v (%v)", left, err)
	}
}
