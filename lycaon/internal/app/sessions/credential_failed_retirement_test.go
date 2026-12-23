package sessions

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

type coverageBatchStore struct {
	failingFileValueStore
	failAfter atomic.Int32
	failures  atomic.Int32
}

func (s *coverageBatchStore) Set(id, value string) error {
	if limit := s.failAfter.Load(); limit > 0 && s.sets.Load() >= limit {
		s.failures.Add(1)
		return errors.New("synthetic persistence failure")
	}
	return s.failingFileValueStore.Set(id, value)
}

func TestCredentialFailedRetirementAndWithdrawal(t *testing.T) {
	// The deletion is always last. Place it exactly at the 64th entry
	// or after a successful 64-file commit and one additional new value.
	for _, added := range []int{credentialBatchFiles - 1, credentialBatchFiles + 1} {
		for _, detach := range []bool{false, true} {
			t.Run(fmt.Sprintf("added-%d/detach-%t", added, detach), func(t *testing.T) {
				coverageFailedRetirement(t, added, detach)
			})
		}
	}
}

const (
	coverageOldValue = "coverage-former-candidate-3012"
	coverageAuthored = "coverage-model-authored-8375"
)

func coverageFailedRetirement(t *testing.T, added int, detach bool) {
	ctx := t.Context()
	files, root, _ := coverageControlledCoverage(t)
	store := &coverageBatchStore{}
	testutil.FailErr(t, "attach storage", files.harvest.RestoreFiles(store))
	var loss atomic.Uint64
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Root: root, Watching: true, Registered: true, Complete: true, Incarnation: 3, LossEpoch: loss.Load()}
	}
	elapsed := make(chan time.Time)
	close(elapsed)
	files.index.after = func(time.Duration) <-chan time.Time { return elapsed }
	var pause atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	files.index.onScan = func(_, _ string) {
		if pause.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
	}
	old := filepath.Join(root, ".env")
	testutil.FailErr(t, "seed prior binding", os.WriteFile(old, []byte("TOKEN="+coverageOldValue+"\n"), 0600))
	testutil.FailErr(t, "baseline", awaitCredentials(ctx, files))
	if store.sets.Load() != 1 {
		t.Fatal("missing baseline persistence")
	}
	testutil.FailErr(t, "remove prior binding", os.Remove(old))
	coverageWriteBatch(t, files, root, added)
	committed := added / credentialBatchFiles
	store.failAfter.Store(int32(1 + committed))
	loss.Add(1)
	if err := awaitCredentials(ctx, files); !errors.Is(err, projectroot.ErrCoverageStorage) {
		t.Fatalf("unexpected persistence result %T", err)
	}
	testutil.FailErr(t, "join failed work", files.index.work.Wait(ctx))
	if store.failures.Load() != 3 || int(store.sets.Load()) != 1+committed {
		t.Fatalf("unexpected persistence counts: failed=%d stored=%d", store.failures.Load(), store.sets.Load())
	}
	current, err := files.Current(ctx, "proj-1")
	testutil.FailErr(t, "inspect failed root", err)
	if current {
		t.Fatal("failed deletion yielded current evidence")
	}
	files.index.mu.Lock()
	slot := files.index.roots[credentialRootKey("proj-1", "r1")]
	files.index.mu.Unlock()
	if slot == nil || !slot.known[".env"] || len(slot.known) != 1+credentialBatchFiles*committed {
		t.Fatal("failed batch published its path changes")
	}
	coverageRequireBindings(t, files.harvest, 1+credentialBatchFiles*committed, 0, false)
	store.failAfter.Store(0)
	files.RetryCoverage("proj-1")
	if detach {
		pause.Store(true)
		result := make(chan error, 1)
		go func() { result <- awaitCredentials(ctx, files) }()
		testutil.AwaitClosed(t, "retry entered", entered)
		testutil.FailErr(t, "detach during recovery", files.queries.DeleteProjectRoot(ctx, db.DeleteProjectRootParams{ID: "r1", ProjectID: "proj-1"}))
		testutil.FailErr(t, "reconcile withdrawal", awaitCredentials(ctx, files))
		resume()
		testutil.FailErr(t, "join withdrawn waiter", testutil.Receive(t, "withdrawn result", result))
		testutil.FailErr(t, "drain retirement", files.index.work.Wait(ctx))
		if !slot.withdrawn || len(slot.known) != 0 {
			t.Fatal("withdrawn root retained bindings")
		}
		coverageRequireBindings(t, files.harvest, 0, 1+credentialBatchFiles*committed, true)
	} else {
		testutil.FailErr(t, "retry absent deletion", awaitCredentials(ctx, files))
		testutil.FailErr(t, "join successful retry", files.index.work.Wait(ctx))
		if slot.known[".env"] || len(slot.known) != added {
			t.Fatal("retry did not publish current paths")
		}
		coverageRequireBindings(t, files.harvest, added, 1, true)
	}
	// Store format retains values without liveness. Only rediscovery
	// establishes active bindings in a new runtime.
	restored := secretharvest.NewRuntime(files.fp)
	testutil.FailErr(t, "restore retained bytes", restored.RestoreFiles(store))
	retained := 1 + added
	if detach {
		retained = 1 + credentialBatchFiles*committed
	}
	coverageRequireBindings(t, restored, 0, retained, true)
	testutil.FailErr(t, "delete project evidence", files.ForgetProject(ctx, "proj-1"))
	if len(files.harvest.FileValues("proj-1")) != 0 || len(store.IDs()) != 0 {
		t.Fatal("forgotten project retained file evidence")
	}
}

func coverageWriteBatch(t *testing.T, files *credentialFiles, root string, added int) {
	t.Helper()
	// A single chain gives the same file order on every filesystem.
	testutil.FailErr(t, "record authorship", files.Authored(t.Context(), tools.AuthoredCredentialValues{
		ProjectID: "proj-1", RootSessionID: "root", SessionID: "root", ToolCallID: "call", RootID: "r1", Path: "d/.env", Values: []string{coverageAuthored},
	}))
	dir := root
	for n := range added {
		dir = filepath.Join(dir, "d")
		testutil.FailErr(t, "create child", os.Mkdir(dir, 0700))
		payload := fmt.Sprintf("TOKEN=coverage-batch-value-%04d\n", n)
		if n == 0 {
			payload += "AUTHORED=" + coverageAuthored + "\n"
		}
		testutil.FailErr(t, "seed child", os.WriteFile(filepath.Join(dir, ".env"), []byte(payload), 0600))
	}
}

func coverageRequireBindings(t *testing.T, h *secretharvest.Runtime, active, retired int, oldRetired bool) {
	t.Helper()
	var live, former int
	var sawOld bool
	for _, v := range h.FileValues("proj-1") {
		if v.Secret() == coverageAuthored {
			t.Fatal("authored value became harvested evidence")
		}
		if v.Secret() == coverageOldValue {
			sawOld = v.Retired == oldRetired
		}
		if v.Retired {
			former++
		} else {
			live++
		}
	}
	if live != active || former != retired || !sawOld {
		t.Fatalf("unexpected binding status: active=%d retired=%d old state matched=%t", live, former, sawOld)
	}
}
