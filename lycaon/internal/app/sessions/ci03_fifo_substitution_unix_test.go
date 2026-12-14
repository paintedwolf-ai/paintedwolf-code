//go:build unix

package sessions

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCI03FIFOSubstitutionAtBeforeOpenDoesNotBlockAndRecovers(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 41}
	}
	files.index.transientBackoff = time.Millisecond
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })

	envPath := filepath.Join(rootDir, ".env")
	testutil.FailErr(t, "seed regular .env", os.WriteFile(envPath, []byte("TOKEN=regular-before-fifo-1111\n"), 0o600))

	// Replace .env with a FIFO right between Lstat and Open on the first pass.
	// With O_NONBLOCK|O_NOFOLLOW openAnchoredRegularFile returns immediately
	// with errCredentialIdentityMismatch (never hanging on the FIFO), and the
	// next pass observes the FIFO (non-regular, skipped safely) with bounded
	// completion and clean shutdown.
	var swapped atomic.Bool
	files.index.onAnchoredHook = func(stage, rel string) {
		if stage == "before_open" && rel == ".env" && swapped.CompareAndSwap(false, true) {
			_ = os.Remove(envPath)
			_ = syscall.Mkfifo(envPath, 0o600)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	testutil.FailErr(t, "await bounded completion after FIFO swap", awaitCredentials(ctx, files))
	if !swapped.Load() {
		t.Fatal("before_open FIFO substitution hook did not fire")
	}
	if got := rootCounters(files, "proj-1", "r1"); got.TotalCandidateOpens != 0 {
		t.Fatalf("FIFO substitution counted %d opens, want 0", got.TotalCandidateOpens)
	}
	if len(files.harvest.FileValues("proj-1")) != 0 {
		t.Fatalf("FIFO substitution leaked unexpected values: %+v", files.harvest.FileValues("proj-1"))
	}
}
