package git

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// Git tells an edited file by its size and time, and reads it only when the
// index is not newer. An edit of the same length in the second the file was
// staged is therefore seen by the time of the index alone.
func TestAnEditRightAfterStagingIsCommitted(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string]GitCommitOpts{
		"everything":   {},
		"chosen files": {Paths: []string{"kept.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newChangeScene(t)
			// Without it a changed inode time can give the edit away.
			gittest.Run(t, s.repo, "config", "core.trustctime", "false")
			second := time.Now().Add(-time.Hour).Truncate(time.Second)
			at := func(path string) {
				testutil.FailErr(t, "set time", os.Chtimes(filepath.Join(s.repo, path), second, second))
			}
			s.write(t, "kept.txt", "first\n")
			at("kept.txt")
			gittest.Run(t, s.repo, "add", "--", "kept.txt")
			at(filepath.Join(".git", "index"))
			s.write(t, "kept.txt", "later\n")
			at("kept.txt")

			testutil.FailErr(t, "commit", commit(opts)(t.Context(), s))
			if got := gittest.Run(t, s.repo, "show", "HEAD:kept.txt"); got != "later" && got != "later\n" {
				t.Errorf("the commit holds %q, want what is on disk", got)
			}
		})
	}
}

func TestEveryCopyOfAnIndexKeepsItsTime(t *testing.T) {
	t.Parallel()
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	for name, copyIndex := range map[string]func(*testing.T, string, string) string{
		"to prepare a change": func(t *testing.T, repo, index string) string {
			dest := filepath.Join(t.TempDir(), "index")
			testutil.FailErr(t, "copy", copyIndexFile(index, dest))
			return dest
		},
		"to rehearse a change": func(t *testing.T, repo, index string) string {
			p := &preparedOperation{scratch: t.TempDir()}
			dest := filepath.Join(p.scratch, "index")
			testutil.FailErr(t, "copy", p.copyIndexFile(index, dest))
			return dest
		},
		"to replace the index": func(t *testing.T, repo, index string) string {
			lock, err := NewManagerAt(t.TempDir()).lockIndex(repo)
			testutil.FailErr(t, "lock", err)
			defer func() { testutil.FailErr(t, "give back", lock.giveBack()) }()
			prepared := filepath.Join(t.TempDir(), "index")
			testutil.FailErr(t, "prepare", copyIndexFile(index, prepared))
			testutil.FailErr(t, "replace", lock.replaceWith(prepared))
			return index
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newChangeScene(t)
			index := filepath.Join(s.repo, ".git", "index")
			testutil.FailErr(t, "set time", os.Chtimes(index, old, old))
			info, err := os.Stat(copyIndex(t, s.repo, index))
			testutil.FailErr(t, "read copy", err)
			if !info.ModTime().Equal(old) {
				t.Errorf("the copy is from %v, its source from %v", info.ModTime(), old)
			}
		})
	}
}

// An edit of the same length, made in the second the commit wrote its index
// and before that index becomes the checkout's, is still shown as a change.
func TestAnEditWhileEverythingIsCommittedStaysVisible(t *testing.T) {
	t.Parallel()
	s := newChangeScene(t)
	gittest.Run(t, s.repo, "config", "core.trustctime", "false")
	second := time.Now().Add(-time.Hour).Truncate(time.Second)
	at := func(path string) { testutil.FailErr(t, "set time", os.Chtimes(path, second, second)) }
	file := filepath.Join(s.repo, "kept.txt")
	s.write(t, "kept.txt", "first\n")
	at(file)

	private := ""
	s.mgr.did = func() {
		if private != "" || strings.TrimSpace(gittest.Run(t, s.repo, "log", "-1", "--format=%s")) != "Change" {
			return
		}
		record, err := filepath.Glob(filepath.Join(s.mgr.lockRecords, "*.new"))
		if err != nil || len(record) != 1 {
			t.Fatalf("prepared index %q (%v)", record, err)
		}
		private = record[0]
		s.write(t, "kept.txt", "later\n")
		at(file)
		at(private)
	}
	testutil.FailErr(t, "commit", commit(GitCommitOpts{})(t.Context(), s))
	if private == "" {
		t.Fatal("the file was not edited during the commit")
	}
	if got := strings.TrimSpace(gittest.Run(t, s.repo, "show", "HEAD:kept.txt")); got != "first" {
		t.Errorf("the commit holds %q, want what was there when it began", got)
	}
	if got := strings.TrimSpace(gittest.Run(t, s.repo, "diff", "--name-only")); got != "kept.txt" {
		t.Errorf("Git shows %q as changed, want kept.txt", got)
	}
}

// Wherever the program was ended, its next start leaves nothing of its own
// behind, and leaves alone what is not its own.
func TestOnlyALockWhoseProcessEndedIsGivenBack(t *testing.T) {
	t.Parallel()
	self, ok := osprocess.IncarnationOf(os.Getpid())
	if !ok {
		t.Fatal("this process has no identity")
	}
	// The same process ID, given to a process that started earlier.
	ended := osprocess.Incarnation{PID: self.PID, Start: self.Start - 1}
	const token = "TOKEN"
	for name, tc := range map[string]struct {
		holder       osprocess.Incarnation
		lock, staged string
		kept         bool
	}{
		"before it took the lock":       {holder: ended, staged: token},
		"while it held the lock":        {holder: ended, lock: token},
		"while it replaced the index":   {holder: ended, lock: token, staged: "half an index"},
		"with Git's empty lock there":   {holder: ended, lock: "\x00", kept: true},
		"with another program's lock":   {holder: ended, lock: "DIRC", staged: token, kept: true},
		"but it still runs":             {holder: self, lock: token, kept: true},
		"but nobody can say it is gone": {lock: token, kept: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newChangeScene(t)
			claim := indexClaim{Checkout: s.repo, Index: filepath.Join(s.repo, ".git", "index"), Token: token, Holder: tc.holder}
			records := t.TempDir()
			record := filepath.Join(records, token+".json")
			raw, err := json.Marshal(claim)
			testutil.FailErr(t, "encode", err)
			lock := strings.Trim(tc.lock, "\x00")
			testutil.FailErr(t, "record", os.WriteFile(record, raw, 0o600))
			if tc.lock != "" {
				testutil.FailErr(t, "lock", os.WriteFile(claim.lockPath(), []byte(lock), 0o600))
			}
			if tc.staged != "" {
				testutil.FailErr(t, "stage", os.WriteFile(claim.stagedPath(), []byte(tc.staged), 0o600))
			}

			<-NewManagerAt(records).SettleIndexLocks(t.Context())

			got, err := os.ReadFile(claim.lockPath())
			if tc.kept && (err != nil || string(got) != lock) {
				t.Errorf("the lock holds %q (%v), want %q", got, err, lock)
			}
			if !tc.kept && !os.IsNotExist(err) {
				t.Errorf("the lock is still there: %q (%v)", got, err)
			}
			for _, path := range []string{record, claim.stagedPath()} {
				if _, err := os.Lstat(path); tc.holder == ended && !os.IsNotExist(err) {
					t.Errorf("%s is still there (%v)", filepath.Base(path), err)
				}
			}
		})
	}
}
