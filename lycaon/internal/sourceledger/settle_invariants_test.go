package sourceledger

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestCommandWindowStartInventoryContainsEveryEarlierWrite verifies I2 (and I1)
// for command window start anchoring: over generated bursts of creates, writes,
// renames, deletes, and nested directories issued with no pause before
// OpenCommandWindow on a watched root with a provable barrier, the start
// inventory named by the window equals the tree on disk and takes zero timed waits.
func TestCommandWindowStartInventoryContainsEveryEarlierWrite(t *testing.T) {
	ctx := t.Context()
	ledger := openDiskLedger(t)
	store := ledger.store
	root := ledger.root
	t.Cleanup(func() { _ = store.Snapshots.Close() })

	// Enable real start settlement (openDiskLedger zeroes it for synthetic tests).
	store.Commands.startUnprovenGrace = windowStartUnprovenGrace
	store.Commands.startQuietWait = windowStartQuietWait

	writeRootFile(t, root, "seed.go", "package seed\n")
	repochangetest.Watch(t, root)
	repochangetest.Acquire(t)

	waits := repochangetest.CountQuietWaits(t)

	rng := rand.New(rand.NewPCG(301, 302))
	live := []string{"seed.go"}
	seq := 0

	for round := range 10 {
		burstSize := 1 + rng.IntN(5)
		for range burstSize {
			seq++
			op := rng.IntN(5)
			switch {
			case op == 0 || len(live) == 0:
				rel := fmt.Sprintf("cmd_%03d.go", seq)
				writeRootFile(t, root, rel, fmt.Sprintf("package cmd // %d\n", seq))
				live = append(live, rel)
			case op == 1:
				rel := fmt.Sprintf("dir_%d/sub_%d/cmd_%03d.go", rng.IntN(3), rng.IntN(2), seq)
				writeRootFile(t, root, rel, fmt.Sprintf("package sub // %d\n", seq))
				live = append(live, rel)
			case op == 2:
				idx := rng.IntN(len(live))
				writeRootFile(t, root, live[idx], fmt.Sprintf("package cmd // edit %d\n", seq))
			case op == 3:
				idx := rng.IntN(len(live))
				oldRel := live[idx]
				newRel := fmt.Sprintf("mv_%d/c_%03d.go", rng.IntN(3), seq)
				newAbs := filepath.Join(root, filepath.FromSlash(newRel))
				testutil.FailErr(t, "mkdir rename target", os.MkdirAll(filepath.Dir(newAbs), 0o755))
				testutil.FailErr(t, "rename", os.Rename(filepath.Join(root, filepath.FromSlash(oldRel)), newAbs))
				live[idx] = newRel
			default:
				idx := rng.IntN(len(live))
				testutil.FailErr(t, "remove", os.Remove(filepath.Join(root, filepath.FromSlash(live[idx]))))
				live = append(live[:idx], live[idx+1:]...)
			}
		}

		window := openTestWindow(t, store, ctx, root, fmt.Sprintf("echo round-%d", round))
		startSnapID := window.window.currentStart()

		want := make(map[string]string)
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			want[filepath.ToSlash(rel)] = sourceblob.ContentSHA(data)
			return nil
		})
		testutil.FailErr(t, "walk disk", err)

		got := make(map[string]string)
		testutil.FailErr(t, "read start snapshot", store.Snapshots.ForEachEntry(ctx, startSnapID, func(entry sourcesnapshot.Entry) error {
			got[entry.Path] = entry.SHA256
			return nil
		}))

		testutil.FailErr(t, "close window", window.Close(ctx))
		<-window.Settled()

		if len(got) != len(want) {
			t.Fatalf("round %d start inventory count = %d, want %d\ngot=%v\nwant=%v", round, len(got), len(want), got, want)
		}
		for path, wantHash := range want {
			if got[path] != wantHash {
				t.Fatalf("round %d path %q hash = %q, want %q", round, path, got[path], wantHash)
			}
		}
	}

	if got := waits.Load(); got != 0 {
		t.Fatalf("timed waits taken on proven command window starts = %d, want 0", got)
	}
}

type recordedInventoryRequest struct {
	commandsInventoryPort
	last chan InventoryRequest
}

func (r recordedInventoryRequest) EnsureInventory(ctx context.Context, req InventoryRequest) error {
	select {
	case r.last <- req:
	default:
	}
	return r.commandsInventoryPort.EnsureInventory(ctx, req)
}

func readSnapshotHashes(t *testing.T, ctx context.Context, store *Store, snapshotID string) map[string]string {
	t.Helper()
	got := make(map[string]string)
	testutil.FailErr(t, "read start snapshot", store.Snapshots.ForEachEntry(ctx, snapshotID, func(entry sourcesnapshot.Entry) error {
		got[entry.Path] = entry.SHA256
		return nil
	}))
	return got
}

// TestCommandWindowStartForcesAuthoritativeReadUnlessDeliveryProven verifies
// that anchorStart uses incremental capture without timed grace when delivery
// is proven (SettleQuiet), and forces an authoritative VerifyContent read
// whenever delivery cannot be proven (SettleUnsettled under blocked observer
// delivery while ChangeTokenTrusted is still true, SettleUnproven including a
// false WaitQuiet result, and SettleUnwatched).
func TestCommandWindowStartForcesAuthoritativeReadUnlessDeliveryProven(t *testing.T) {
	t.Run("proven watched root uses incremental capture without timed wait", func(t *testing.T) {
		ctx := t.Context()
		ledger := openDiskLedger(t)
		store, root := ledger.store, ledger.root
		t.Cleanup(func() { _ = store.Snapshots.Close() })
		store.Commands.startUnprovenGrace = windowStartUnprovenGrace
		store.Commands.startQuietWait = windowStartQuietWait

		writeRootFile(t, root, "seed.go", "package seed\n")
		repochangetest.Watch(t, root)
		forceTestPass(t, store, ctx, root)

		waits := repochangetest.CountQuietWaits(t)
		recorder := recordedInventoryRequest{store.Commands.inventory, make(chan InventoryRequest, 1)}
		store.Commands.inventory = recorder

		writeRootFile(t, root, "proven.go", "package proven\n")
		window := openTestWindow(t, store, ctx, root, "echo proven")

		req := testutil.Receive(t, "recorded inventory request", recorder.last)
		if req.Force {
			t.Fatal("proven watched start set Force = true, want false")
		}
		if req.Verify.Normalized() != sourcesnapshot.VerifyStat {
			t.Fatalf("proven watched start Verify = %q, want VerifyStat", req.Verify)
		}
		if got := waits.Load(); got != 0 {
			t.Fatalf("proven watched start timed waits = %d, want 0", got)
		}
		got := readSnapshotHashes(t, ctx, store, window.window.currentStart())
		wantHash := sourceblob.ContentSHA([]byte("package proven\n"))
		if got["proven.go"] != wantHash {
			t.Fatalf("proven.go hash = %q, want %q", got["proven.go"], wantHash)
		}
		closeAndSettle(t, ctx, window)
	})

	t.Run("watched root with blocked delivery forces authoritative read despite trusted coverage", func(t *testing.T) {
		ctx := t.Context()
		ledger := openDiskLedger(t)
		store, root := ledger.store, ledger.root
		t.Cleanup(func() { _ = store.Snapshots.Close() })
		store.Commands.startUnprovenGrace = windowStartUnprovenGrace
		store.Commands.startQuietWait = 120 * time.Millisecond

		writeRootFile(t, root, "seed.go", "package seed\n")
		repochangetest.Watch(t, root)
		forceTestPass(t, store, ctx, root)
		prevState, err := store.Inventory.InventoryState(ctx, "p1", inventoryBranch(onDiskRoots(root)), 0)
		testutil.FailErr(t, "seed inventory state", err)
		if prevState.SnapshotID == "" {
			t.Fatal("expected non-empty seed snapshot ID")
		}

		if !sourcesnapshot.ChangeTokenTrusted([]sourcesnapshot.Root{{Path: root}}) {
			t.Fatal("expected ChangeTokenTrusted to be true for watched root")
		}

		release := repochangetest.HoldDelivery(t, root)
		recorder := recordedInventoryRequest{store.Commands.inventory, make(chan InventoryRequest, 1)}
		store.Commands.inventory = recorder

		writeRootFile(t, root, "blocked_before_open.go", "package blocked\n")
		window := openTestWindow(t, store, ctx, root, "echo blocked")
		if !sourcesnapshot.ChangeTokenTrusted([]sourcesnapshot.Root{{Path: root}}) {
			t.Fatal("expected ChangeTokenTrusted to remain true while delivery is blocked")
		}
		startSnapID := window.window.currentStart()
		release()

		req := testutil.Receive(t, "recorded inventory request", recorder.last)
		if !req.Force {
			t.Fatal("unsettled watched start set Force = false, want true")
		}
		if req.Verify != sourcesnapshot.VerifyContent {
			t.Fatalf("unsettled watched start Verify = %q, want VerifyContent", req.Verify)
		}
		if startSnapID == prevState.SnapshotID {
			t.Fatalf("unsettled watched start reused stale snapshot %q", startSnapID)
		}
		got := readSnapshotHashes(t, ctx, store, startSnapID)
		wantHash := sourceblob.ContentSHA([]byte("package blocked\n"))
		if got["blocked_before_open.go"] != wantHash {
			t.Fatalf("blocked_before_open.go hash = %q, want %q", got["blocked_before_open.go"], wantHash)
		}
		closeAndSettle(t, ctx, window)
	})

	t.Run("unproven barrier with false WaitQuiet forces authoritative read", func(t *testing.T) {
		ctx := t.Context()
		repochangetest.DisableSentinel(t)
		ledger := openDiskLedger(t)
		store, root := ledger.store, ledger.root
		t.Cleanup(func() { _ = store.Snapshots.Close() })
		store.Commands.startUnprovenGrace = windowStartUnprovenGrace
		store.Commands.startQuietWait = windowStartQuietWait

		writeRootFile(t, root, "seed.go", "package seed\n")
		repochangetest.Watch(t, root)
		forceTestPass(t, store, ctx, root)

		restoreDebounce := repochange.UseDebounce(ctx, 10*time.Second)
		t.Cleanup(restoreDebounce)
		var waits atomic.Int64
		failWait := func(context.Context, time.Duration) bool {
			waits.Add(1)
			return false
		}
		prevWait := repochange.QuietWaitForTest.Swap(&failWait)
		t.Cleanup(func() { repochange.QuietWaitForTest.Store(prevWait) })

		recorder := recordedInventoryRequest{store.Commands.inventory, make(chan InventoryRequest, 1)}
		store.Commands.inventory = recorder

		writeRootFile(t, root, "unproven_before_open.go", "package unproven\n")
		window := openTestWindow(t, store, ctx, root, "echo unproven")

		req := testutil.Receive(t, "recorded inventory request", recorder.last)
		if waits.Load() == 0 {
			t.Fatal("unproven barrier did not invoke WaitQuiet fallback")
		}
		if !req.Force {
			t.Fatal("unproven start set Force = false, want true")
		}
		if req.Verify != sourcesnapshot.VerifyContent {
			t.Fatalf("unproven start Verify = %q, want VerifyContent", req.Verify)
		}
		got := readSnapshotHashes(t, ctx, store, window.window.currentStart())
		wantHash := sourceblob.ContentSHA([]byte("package unproven\n"))
		if got["unproven_before_open.go"] != wantHash {
			t.Fatalf("unproven_before_open.go hash = %q, want %q", got["unproven_before_open.go"], wantHash)
		}
		closeAndSettle(t, ctx, window)
	})

	t.Run("unwatched root forces authoritative read", func(t *testing.T) {
		ctx := t.Context()
		ledger := openDiskLedger(t)
		store, root := ledger.store, ledger.root
		t.Cleanup(func() { _ = store.Snapshots.Close() })
		store.Commands.startUnprovenGrace = windowStartUnprovenGrace
		store.Commands.startQuietWait = windowStartQuietWait

		writeRootFile(t, root, "seed.go", "package seed\n")
		forceTestPass(t, store, ctx, root)

		recorder := recordedInventoryRequest{store.Commands.inventory, make(chan InventoryRequest, 1)}
		store.Commands.inventory = recorder

		writeRootFile(t, root, "unwatched_before_open.go", "package unwatched\n")
		window := openTestWindow(t, store, ctx, root, "echo unwatched")

		req := testutil.Receive(t, "recorded inventory request", recorder.last)
		if !req.Force {
			t.Fatal("unwatched start set Force = false, want true")
		}
		if req.Verify != sourcesnapshot.VerifyContent {
			t.Fatalf("unwatched start Verify = %q, want VerifyContent", req.Verify)
		}
		got := readSnapshotHashes(t, ctx, store, window.window.currentStart())
		wantHash := sourceblob.ContentSHA([]byte("package unwatched\n"))
		if got["unwatched_before_open.go"] != wantHash {
			t.Fatalf("unwatched_before_open.go hash = %q, want %q", got["unwatched_before_open.go"], wantHash)
		}
		closeAndSettle(t, ctx, window)
	})
}

// TestEnsureInventoryVerifyContentCoalescingAndSuspension verifies:
//  1. A command-start VerifyContent request joining an active VerifyStat pass
//     waits for the covering VerifyContent rerun.
//  2. A subsequent eager VerifyStat refresh for the same generation cannot
//     downgrade the queued VerifyContent rerun.
//  3. SuspendInventory cancels an in-flight pass and a roots-generation change
//     after resume runs a fresh pass rather than serving the stale baseline.
func TestEnsureInventoryVerifyContentCoalescingAndSuspension(t *testing.T) {
	t.Run("VerifyContent waiter joins active VerifyStat pass and survives eager VerifyStat refresh", func(t *testing.T) {
		ctx := t.Context()
		ledger := openDiskLedger(t)
		store, root := ledger.store, ledger.root
		t.Cleanup(func() { _ = store.Snapshots.Close() })

		writeRootFile(t, root, "seed.go", "package seed\n")
		repochangetest.Watch(t, root)
		roots := onDiskRoots(root)
		testutil.FailErr(t, "seed inventory", store.Inventory.EnsureInventory(ctx, InventoryRequest{
			ProjectID: "p1", RootsGeneration: 1, Roots: roots, Force: true, Wait: true,
		}))

		// Hold debounce so disk writes are not delivered via watcher deltas;
		// only an authoritative VerifyContent pass can observe them.
		restoreDebounce := repochange.UseDebounce(ctx, 10*time.Second)
		t.Cleanup(restoreDebounce)

		pass1Entered := make(chan struct{})
		releasePass1 := make(chan struct{})
		var passCount atomic.Int64
		var once sync.Once
		store.Inventory.commands = beforePassCompletes{
			inventoryCommandsPort: store.Inventory.commands,
			before: func() {
				passCount.Add(1)
				once.Do(func() {
					close(pass1Entered)
					<-releasePass1
				})
			},
		}

		// Start an active cheap (VerifyStat) pass.
		pass1Done := make(chan error, 1)
		go func() {
			pass1Done <- store.Inventory.EnsureInventory(ctx, InventoryRequest{
				ProjectID: "p1", RootsGeneration: 1, Roots: roots, Force: true, Verify: sourcesnapshot.VerifyStat, Wait: true,
			})
		}()
		testutil.AwaitClosed(t, "VerifyStat pass enters", pass1Entered)

		// Land a new write while pass 1 is still active and debounce is held.
		writeRootFile(t, root, "written_during_stat_pass.go", "package during\n")

		// Command-start authoritative request joins the active VerifyStat job.
		authDone := make(chan error, 1)
		go func() {
			authDone <- store.Inventory.EnsureInventory(ctx, InventoryRequest{
				ProjectID: "p1", RootsGeneration: 1, Roots: roots, Force: true, Verify: sourcesnapshot.VerifyContent, Wait: true,
			})
		}()

		scopeKey := (InventoryRequest{ProjectID: "p1", Roots: roots}).scopeKey()
		testutil.WaitFor(t, "VerifyContent merged onto active job", func() bool {
			store.Inventory.inventoryMu.Lock()
			defer store.Inventory.inventoryMu.Unlock()
			active := store.Inventory.inventoryJobs[scopeKey]
			return active != nil && active.request.Verify == sourcesnapshot.VerifyContent
		})

		select {
		case err := <-authDone:
			t.Fatalf("VerifyContent waiter returned before pass 1 finished: %v", err)
		default:
		}

		// An eager VerifyStat refresh for the same generation must NOT downgrade VerifyContent.
		testutil.FailErr(t, "eager VerifyStat refresh", store.Inventory.EnsureInventory(ctx, InventoryRequest{
			ProjectID: "p1", RootsGeneration: 1, Roots: roots, Force: true, Verify: sourcesnapshot.VerifyStat, Wait: false,
		}))
		store.Inventory.inventoryMu.Lock()
		active := store.Inventory.inventoryJobs[scopeKey]
		gotVerify := sourcesnapshot.Verify("")
		if active != nil {
			gotVerify = active.request.Verify
		}
		store.Inventory.inventoryMu.Unlock()
		if gotVerify != sourcesnapshot.VerifyContent {
			t.Fatalf("eager VerifyStat downgraded queued Verify to %q, want VerifyContent", gotVerify)
		}

		// Release pass 1; the job must loop and execute the covering VerifyContent rerun.
		close(releasePass1)
		testutil.FailErr(t, "pass 1 finished", testutil.Receive(t, "pass 1 done", pass1Done))
		testutil.FailErr(t, "VerifyContent waiter finished", testutil.Receive(t, "VerifyContent done", authDone))

		if got := passCount.Load(); got < 2 {
			t.Fatalf("inventory pass count = %d, want >= 2 (stat pass + covering VerifyContent rerun)", got)
		}
		state, err := store.Inventory.InventoryState(ctx, "p1", inventoryBranch(roots), 1)
		testutil.FailErr(t, "inventory state after VerifyContent rerun", err)
		gotHashes := readSnapshotHashes(t, ctx, store, state.SnapshotID)
		wantHash := sourceblob.ContentSHA([]byte("package during\n"))
		if gotHashes["written_during_stat_pass.go"] != wantHash {
			t.Fatalf("written_during_stat_pass.go hash = %q, want %q", gotHashes["written_during_stat_pass.go"], wantHash)
		}
	})

	t.Run("suspension during roots-generation change does not serve stale baseline", func(t *testing.T) {
		ctx := t.Context()
		ledger := openDiskLedger(t)
		store, root := ledger.store, ledger.root
		t.Cleanup(func() { _ = store.Snapshots.Close() })

		writeRootFile(t, root, "seed.go", "package seed\n")
		repochangetest.Watch(t, root)
		roots := onDiskRoots(root)
		testutil.FailErr(t, "gen 1 inventory", store.Inventory.EnsureInventory(ctx, InventoryRequest{
			ProjectID: "p1", RootsGeneration: 1, Roots: roots, Force: true, Wait: true,
		}))
		gen1State, err := store.Inventory.InventoryState(ctx, "p1", inventoryBranch(roots), 1)
		testutil.FailErr(t, "gen 1 state", err)

		resume, err := store.Inventory.SuspendInventory(ctx, "p1")
		testutil.FailErr(t, "suspend inventory", err)

		if err := store.Inventory.EnsureInventory(ctx, InventoryRequest{
			ProjectID: "p1", RootsGeneration: 2, Roots: roots, Wait: true,
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("EnsureInventory while suspended = %v, want context.Canceled", err)
		}

		writeRootFile(t, root, "gen2.go", "package gen2\n")
		resume()

		testutil.FailErr(t, "gen 2 inventory", store.Inventory.EnsureInventory(ctx, InventoryRequest{
			ProjectID: "p1", RootsGeneration: 2, Roots: roots, Wait: true,
		}))
		gen2State, err := store.Inventory.InventoryState(ctx, "p1", inventoryBranch(roots), 2)
		testutil.FailErr(t, "gen 2 state", err)
		if gen2State.CompletedGeneration != 2 {
			t.Fatalf("CompletedGeneration = %d, want 2", gen2State.CompletedGeneration)
		}
		if gen2State.SnapshotID == gen1State.SnapshotID {
			t.Fatalf("gen 2 reused stale gen 1 snapshot %q", gen2State.SnapshotID)
		}
		gotHashes := readSnapshotHashes(t, ctx, store, gen2State.SnapshotID)
		wantHash := sourceblob.ContentSHA([]byte("package gen2\n"))
		if gotHashes["gen2.go"] != wantHash {
			t.Fatalf("gen2.go hash = %q, want %q", gotHashes["gen2.go"], wantHash)
		}
	})
}
