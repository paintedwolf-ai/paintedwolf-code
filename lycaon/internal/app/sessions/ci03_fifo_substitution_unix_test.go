//go:build unix

package sessions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestCI03FIFOSubstitutionAtBeforeOpenDoesNotBlockAndRecovers(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 41}
	}
	files.index.transientBackoff = time.Millisecond
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(cleanupCtx))
	})

	envPath := filepath.Join(rootDir, ".env")
	testutil.FailErr(t, "seed regular .env", os.WriteFile(envPath, []byte("TOKEN=regular-before-fifo-1111\n"), 0o600))

	// Replace .env with a FIFO right between Lstat and Open on the first pass.
	// With O_NONBLOCK|O_NOFOLLOW openAnchoredRegularFile returns immediately
	// with errCredentialIdentityMismatch (never hanging on the FIFO), and the
	// next pass observes the FIFO (non-regular, skipped safely) with bounded
	// completion and clean shutdown.
	var swapped atomic.Bool
	var hookMu sync.Mutex
	var hookErr error
	files.index.onAnchoredHook = func(stage, rel string) {
		if stage == "before_open" && rel == ".env" && swapped.CompareAndSwap(false, true) {
			if err := os.Remove(envPath); err != nil {
				hookMu.Lock()
				hookErr = err
				hookMu.Unlock()
				return
			}
			if err := syscall.Mkfifo(envPath, 0o600); err != nil {
				hookMu.Lock()
				hookErr = err
				hookMu.Unlock()
			}
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	testutil.FailErr(t, "await bounded completion after FIFO swap", awaitCredentials(ctx, files))
	if !swapped.Load() {
		t.Fatal("before_open FIFO substitution hook did not fire")
	}
	hookMu.Lock()
	err := hookErr
	hookMu.Unlock()
	testutil.FailErr(t, "before_open FIFO creation", err)
	fifoInfo, statErr := os.Lstat(envPath)
	testutil.FailErr(t, "stat created FIFO", statErr)
	if fifoInfo.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("substituted .env mode = %v, want FIFO", fifoInfo.Mode())
	}
	if got := rootCounters(files, "proj-1", "r1"); got.TotalCandidateOpens != 0 {
		t.Fatalf("FIFO substitution counted %d opens, want 0", got.TotalCandidateOpens)
	}
	if len(files.harvest.FileValues("proj-1")) != 0 {
		t.Fatalf("FIFO substitution leaked unexpected values: %+v", files.harvest.FileValues("proj-1"))
	}
}

func TestCI03NestedDeniedCandidateRetainsFullRelativeProbePath(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	rootDir := attachCredentialRoot(t, files)
	files.index.register = func(context.Context, string) func() { return func() {} }
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 42}
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close index", files.closeCredentialIndex(cleanupCtx))
	})

	// Place a readable root-level .env decoy AND an unreadable nested sub/.env.
	// If CoverageDenied resolved only the basename ".env", AccessChanged() would
	// probe the readable root-level decoy and trigger repeated full retries!
	testutil.FailErr(t, "seed root decoy .env", os.WriteFile(filepath.Join(rootDir, ".env"), []byte("TOKEN=root-decoy-1111\n"), 0o600))
	nestedDir := filepath.Join(rootDir, "secret-nested-sub")
	nestedEnv := filepath.Join(nestedDir, ".env")
	testutil.FailErr(t, "mkdir nested", os.MkdirAll(nestedDir, 0o700))
	testutil.FailErr(t, "seed nested .env", os.WriteFile(nestedEnv, []byte("TOKEN=nested-restored-2222\n"), 0o600))
	testutil.FailErr(t, "chmod 0 nested .env", os.Chmod(nestedEnv, 0))
	t.Cleanup(func() { _ = os.Chmod(nestedEnv, 0o600) })

	if f, err := os.Open(nestedEnv); err == nil {
		_ = f.Close()
		t.Skip("test identity bypasses mode-0 file permissions")
	}

	var scans atomic.Int32
	files.index.onScan = func(string, string) { scans.Add(1) }

	secRT := &security.Runtime{CredentialFiles: files}
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register tool", registry.Register("wait", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "unexpected", nil
	}))
	executor := toolexecution.NewExecutor(nil, registry, "implement")

	// Initial and repeated model + tool callers must all share the single failed
	// pass without triggering extra scans while denial persists.
	for idx := range 3 {
		_, mErr := secRT.ModelScreeningValuesForWait(t.Context(), tools.CredentialWait{ProjectID: "proj-1", SessionID: "s-model"})
		var issue *projectroot.CoverageIssue
		if !errors.As(mErr, &issue) || issue.Reason != projectroot.CoverageReasonPermissionDenied {
			t.Fatalf("model attempt %d error = %v, want CoverageIssue(permission_denied)", idx, mErr)
		}
		if strings.Contains(mErr.Error(), "secret-nested-sub") || strings.Contains(mErr.Error(), ".env") {
			t.Fatalf("model error leaked nested path: %q", mErr.Error())
		}
		_, tErr := executor.Invoke(t.Context(), "wait", map[string]any{}, tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "s-tool", ToolCallID: "tc", Agent: "implement"},
			Effects:  tools.InvocationEffects{CredentialFiles: files},
		})
		reject := toolrejection.AsToolReject(tErr)
		if reject == nil || reject.Code != toolrejection.OutboundSecretScreenFailedCode {
			t.Fatalf("tool attempt %d reject = %+v (err=%v)", idx, reject, tErr)
		}
		if reason, _ := reject.Data["reason"].(string); strings.Contains(reason, "secret-nested-sub") || strings.Contains(reason, ".env") {
			t.Fatalf("tool rejection leaked nested path: %q", reason)
		}
	}
	if got := scans.Load(); got != 1 {
		t.Fatalf("persistent nested denial triggered %d scans, want 1 (decoy root .env must not trigger retries)", got)
	}

	// Restore read permission without any watcher publication → ONE shared recovery.
	testutil.FailErr(t, "restore nested .env mode", os.Chmod(nestedEnv, 0o600))
	testutil.FailErr(t, "recover after nested access restored", awaitCredentials(t.Context(), files))
	if got := scans.Load(); got != 2 {
		t.Fatalf("recovery after nested restore triggered %d scans, want 2", got)
	}
	var sawNested bool
	for _, v := range files.harvest.FileValues("proj-1") {
		if v.Secret() == "nested-restored-2222" && !v.Retired {
			sawNested = true
		}
	}
	if !sawNested {
		t.Fatalf("restored nested .env value was not harvested: %+v", files.harvest.FileValues("proj-1"))
	}
}
