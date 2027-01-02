package sourceledger

import (
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"

	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func forceTestPass(t *testing.T, store *Store, ctx context.Context, root string) {
	t.Helper()
	req, err := store.Commands.windowInventoryRequest(ctx, "p1", onDiskRoots(root))
	testutil.FailErr(t, "inventory request", err)
	req.Force = true
	testutil.FailErr(t, "force inventory pass", store.Inventory.EnsureInventory(ctx, req))
}

func newestEffects(t *testing.T, store *Store, ctx context.Context) map[string]Effect {
	t.Helper()
	walk, err := store.Walk.QueryWalk(ctx, "p1", Baseline{}, 200, 0, CommitLens{})
	testutil.FailErr(t, "query walk", err)
	out := make(map[string]Effect)
	for _, file := range walk.Files {
		for _, effect := range file.Effects {
			if current, seen := out[effect.Path]; !seen || effect.Ordinal > current.Ordinal {
				out[effect.Path] = effect
			}
		}
	}
	return out
}

func wantOutsideEffect(t *testing.T, effects map[string]Effect, path string) {
	t.Helper()
	wantUnattributedEffect(t, effects, path, CauseFilesystemReconcile)
}

func wantUnattributedEffect(t *testing.T, effects map[string]Effect, path, cause string) {
	t.Helper()
	effect, ok := effects[path]
	if !ok {
		t.Fatalf("%s did not reach history: %+v", path, effects)
	}
	if effect.CommandWindowID != "" || effect.SessionID != "" || effect.Origin != api.SourceChangeOriginExternal ||
		effect.Cause != cause || effect.ActorLabel != "Outside app" {
		t.Fatalf("%s effect = %+v, want an unattributed change with cause %s", path, effect, cause)
	}
}

func openSessionWindow(t *testing.T, store *Store, ctx context.Context, root, session string) *OpenCommandWindow {
	t.Helper()
	window, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", Roots: onDiskRoots(root), SessionID: session, Turn: 1, ToolName: "command",
	})
	testutil.FailErr(t, "open window for "+session, err)
	return window
}

// programWindow opens a window the way a program does: its one launch holds it.
func programWindow(t *testing.T, store *Store, ctx context.Context, root string) (*OpenCommandWindow, func()) {
	t.Helper()
	window := openTestWindow(t, store, ctx, root, "./gen.sh; sleep 600")
	release, err := window.Hold(ctx)
	testutil.FailErr(t, "hold window", err)
	window.ReleaseOpener(ctx)
	return window, release
}

func awaitIdle(t *testing.T, window *OpenCommandWindow) {
	t.Helper()
	testutil.WaitFor(t, "command window goes idle", func() bool {
		window.store.windowsMu.Lock()
		defer window.store.windowsMu.Unlock()
		return !window.window.active
	})
}

func TestWindowClaimsDriftOnlyUntilItsLastProcessSettles(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	writeRootFile(t, root, "seed.txt", "seed\n")
	window, release := programWindow(t, store, ctx, root)

	writeRootFile(t, root, "gen.txt", "generated\n")
	deliverWrites(ctx, root, "gen.txt")
	release()
	awaitIdle(t, window)
	if effect := newestEffects(t, store, ctx)["gen.txt"]; effect.CommandWindowID != window.ID {
		t.Fatalf("the last process's output = %+v, want the window, landed by the grace's pass", effect)
	}

	// Both a file with a head and one without go to nobody during the gap.
	writeRootFile(t, root, "gen.txt", "a person's edit\n")
	writeRootFile(t, root, "notes.md", "a person's note\n")
	deliverWrites(ctx, root, "gen.txt", "notes.md")
	forceTestPass(t, store, ctx, root)
	effects := newestEffects(t, store, ctx)
	wantOutsideEffect(t, effects, "gen.txt")
	wantOutsideEffect(t, effects, "notes.md")
	listed := store.Commands.OpenSessionWindows("p1", "s1")
	if len(listed) != 1 || listed[0].Closing {
		t.Fatalf("an idle window must stay registered until its program settles: %+v", listed)
	}

	closeAndSettle(t, ctx, window)
	if !window.IsSettled() {
		t.Fatal("closing an idle window did not settle it")
	}
}

func TestHoldsCountConcurrentProcesses(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	window, first := programWindow(t, store, ctx, root)
	second, err := window.Hold(ctx)
	testutil.FailErr(t, "second hold", err)
	first()
	first() // Releasing twice must not end the other process's hold.
	writeRootFile(t, root, "during.txt", "live\n")
	deliverWrites(ctx, root, "during.txt")
	forceTestPass(t, store, ctx, root)
	if effect := newestEffects(t, store, ctx)["during.txt"]; effect.CommandWindowID != window.ID {
		t.Fatalf("drift with one process still live = %+v, want the window", effect)
	}
	second()
	awaitIdle(t, window)
	closeAndSettle(t, ctx, window)
	if _, err := window.Hold(ctx); !errors.Is(err, ErrWindowClosed) {
		t.Fatalf("hold after close = %v, want ErrWindowClosed", err)
	}
}

// A new process during the grace ends that grace, so the window stays active once
// the grace's settle period has passed, and only the new process's end idles it.
func TestHoldDuringTheGraceKeepsTheWindowActive(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	endSettle := holdSettlePeriods(store)
	peer := openSessionWindow(t, store, ctx, root, "peer")
	peer.ReleaseOpener(ctx)
	window, first := programWindow(t, store, ctx, root)
	first()
	second, err := window.Hold(ctx)
	testutil.FailErr(t, "hold during the grace", err)
	endSettle()
	// Waiting for a peer grace released by the same settle gate proves the
	// settle period has elapsed and completed its pass without idling window.
	awaitIdle(t, peer)
	closeAndSettle(t, ctx, peer)
	window.store.windowsMu.Lock()
	active := window.window.active
	window.store.windowsMu.Unlock()
	if !active {
		t.Fatal("the ended grace idled a window with a live process")
	}
	writeRootFile(t, root, "during.txt", "live\n")
	deliverWrites(ctx, root, "during.txt")
	forceTestPass(t, store, ctx, root)
	if effect := newestEffects(t, store, ctx)["during.txt"]; effect.CommandWindowID != window.ID {
		t.Fatalf("drift after a hold during the grace = %+v, want the window", effect)
	}
	second()
	awaitIdle(t, window)
	closeAndSettle(t, ctx, window)
}

// A pass nobody could claim moves every window's start, so a deletion recorded as
// an outside change is not claimed again by the session left active afterwards.
func TestUnclaimedPassMovesStartsPastADeletion(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	writeRootFile(t, root, "old.txt", "stale\n")
	first := openSessionWindow(t, store, ctx, root, "a")
	second := openSessionWindow(t, store, ctx, root, "b")
	testutil.FailErr(t, "remove old.txt", os.Remove(filepath.Join(root, "old.txt")))
	deliverWrites(ctx, root, "old.txt")
	forceTestPass(t, store, ctx, root)
	wantUnattributedEffect(t, newestEffects(t, store, ctx), "old.txt", CauseUnclaimedCommand)

	closeAndSettle(t, ctx, second)
	writeRootFile(t, root, "later.txt", "later\n")
	deliverWrites(ctx, root, "later.txt")
	closeAndSettle(t, ctx, first)
	effects := newestEffects(t, store, ctx)
	wantUnattributedEffect(t, effects, "old.txt", CauseUnclaimedCommand)
	if effects["later.txt"].CommandWindowID != first.ID {
		t.Fatalf("later file = %+v, want the remaining session's window", effects["later.txt"])
	}
}

func windowPins(t *testing.T, store *Store, ctx context.Context, window *OpenCommandWindow) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for sha := range window.window.retained.shas {
		_, err := store.queries.GetSourceBlobObject(ctx, sha)
		testutil.FailErr(t, "read retained object", err)
		out[sha] = true
	}
	return out
}

// After a re-anchor the window admits against the new start, so that start's
// before-images are what it must keep.
func TestReanchorRetainsTheNewStart(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	window, first := programWindow(t, store, ctx, root)
	first()
	awaitIdle(t, window)

	writeRootFile(t, root, "gap.txt", "gap\n")
	deliverWrites(ctx, root, "gap.txt")
	second, err := window.Hold(ctx)
	testutil.FailErr(t, "hold after the gap", err)
	if pins := windowPins(t, store, ctx, window); !pins[sourceblob.ContentSHA([]byte("gap\n"))] {
		t.Fatalf("pins after the re-anchor = %v, want the gap's file", pins)
	}
	second()
	awaitIdle(t, window)
	closeAndSettle(t, ctx, window)
}

// Without a pass between the edit and the next launch, re-anchoring is what keeps
// the gap out of the window.
func TestReanchorKeepsAGapThatNoPassObservedOutOfTheWindow(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	window, first := programWindow(t, store, ctx, root)
	first()
	awaitIdle(t, window)

	writeRootFile(t, root, "gap.txt", "gap\n")
	deliverWrites(ctx, root, "gap.txt")
	second, err := window.Hold(ctx)
	testutil.FailErr(t, "hold after the gap", err)
	writeRootFile(t, root, "second.txt", "second\n")
	deliverWrites(ctx, root, "second.txt")
	second()
	awaitIdle(t, window)
	effects := newestEffects(t, store, ctx)
	wantOutsideEffect(t, effects, "gap.txt")
	if effects["second.txt"].CommandWindowID != window.ID {
		t.Fatalf("second process's output = %+v, want the window", effects["second.txt"])
	}
	closeAndSettle(t, ctx, window)
}

// A hold whose launch gives up leaves nothing active once the anchor lands.
func TestHoldAbandonedDuringReanchorLeavesTheWindowIdle(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	window, first := programWindow(t, store, ctx, root)
	first()
	awaitIdle(t, window)

	gate := &gatedInventory{commandsInventoryPort: store.Commands.inventory, release: make(chan struct{}), entered: make(chan struct{}, 4)}
	store.Commands.inventory = gate
	waiting, cancel := context.WithCancel(ctx)
	failed := make(chan error, 1)
	go func() {
		_, err := window.Hold(waiting)
		failed <- err
	}()
	testutil.Receive(t, "the anchor pass began", gate.entered)
	cancel()
	if err := testutil.Receive(t, "the abandoned hold returns", failed); !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoned hold = %v", err)
	}
	close(gate.release)
	testutil.WaitFor(t, "the window stops anchoring", func() bool {
		store.Commands.windowsMu.Lock()
		defer store.Commands.windowsMu.Unlock()
		return window.window.anchoring == nil
	})
	if claimant, _ := store.Commands.attributionWindow("p1", onDiskRoots(root)); claimant != nil {
		t.Fatalf("abandoned hold left window %s claiming drift", claimant.id)
	}
	closeAndSettle(t, ctx, window)
}

func TestActiveWindowsOfTwoSessionsAttributeToNobody(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	writeRootFile(t, root, "seed.txt", "seed\n")
	first := openSessionWindow(t, store, ctx, root, "a")
	second := openSessionWindow(t, store, ctx, root, "b")
	writeRootFile(t, root, "Cargo.lock", "lock\n")
	deliverWrites(ctx, root, "Cargo.lock")
	forceTestPass(t, store, ctx, root)
	wantUnattributedEffect(t, newestEffects(t, store, ctx), "Cargo.lock", CauseUnclaimedCommand)
	for _, session := range []string{"a", "b"} {
		authored, err := store.Walk.SessionAuthoredPaths(ctx, "p1", session, "r1")
		testutil.FailErr(t, "session authored paths", err)
		if len(authored) != 0 {
			t.Fatalf("session %s authored %v, want nothing", session, authored)
		}
	}

	// Once one session is left it claims what comes next, not what it saw earlier.
	closeAndSettle(t, ctx, second)
	writeRootFile(t, root, "later.txt", "later\n")
	deliverWrites(ctx, root, "later.txt")
	closeAndSettle(t, ctx, first)
	effects := newestEffects(t, store, ctx)
	wantUnattributedEffect(t, effects, "Cargo.lock", CauseUnclaimedCommand)
	if effects["later.txt"].CommandWindowID != first.ID {
		t.Fatalf("later file = %+v, want the remaining session's window", effects["later.txt"])
	}
}

// failingInventory fails final passes until the test restores the real port.
type failingInventory struct {
	commandsInventoryPort
}

var errPassFailed = errors.New("final pass failed")

func (failingInventory) EnsureInventory(context.Context, InventoryRequest) error {
	return errPassFailed
}

// A failed window may still have drift to its name, so a peer does not claim what
// it might have been.
func TestIncompleteWindowLeavesThePeersDriftToNobody(t *testing.T) {

	repochangetest.Acquire(t)
	store, ctx, root := openLedgerOnDisk(t)
	writeRootFile(t, root, "seed.txt", "seed\n")
	window, release := programWindow(t, store, ctx, root)
	peer := openSessionWindow(t, store, ctx, root, "peer")
	real := store.Commands.inventory
	store.Commands.inventory = failingInventory{real}
	release()
	awaitIdle(t, window)
	store.Commands.inventory = real
	if listed := store.Commands.OpenSessionWindows("p1", "s1"); len(listed) != 1 || !listed[0].Incomplete {
		t.Fatalf("open windows = %+v, want it incomplete", listed)
	}
	if claimant, _ := store.Commands.attributionWindow("p1", onDiskRoots(root)); claimant != nil {
		t.Fatalf("window %s claims with an incomplete peer in doubt", claimant.id)
	}
	writeRootFile(t, root, "Cargo.lock", "lock\n")
	forceTestPass(t, store, ctx, root)
	wantUnattributedEffect(t, newestEffects(t, store, ctx), "Cargo.lock", CauseUnclaimedCommand)
	closeAndSettle(t, ctx, window)
	closeAndSettle(t, ctx, peer)
}

func TestFailedSettlementReportsUnsettledAndListsAsIncomplete(t *testing.T) {

	repochangetest.Acquire(t)
	store, ctx, root := openLedgerOnDisk(t)
	loseInventoryCoverage(store, root)
	writeRootFile(t, root, "seed.txt", "seed\n")
	window := openTestWindow(t, store, ctx, root, "make")
	writeRootFile(t, root, "gen.txt", "generated\n")
	real := store.Commands.inventory
	store.Commands.inventory = failingInventory{real}
	if err := window.Close(ctx); !errors.Is(err, errPassFailed) {
		t.Fatalf("close = %v, want the pass failure", err)
	}
	testutil.AwaitClosed(t, "settlement finishes", window.Settled())
	if window.IsSettled() {
		t.Fatal("a failed final pass reported settled")
	}
	listed := store.Commands.OpenSessionWindows("p1", "s1")
	if len(listed) != 1 || listed[0].ID != window.ID || !listed[0].Incomplete || !listed[0].Closing {
		t.Fatalf("open windows = %+v, want the incomplete window", listed)
	}
	if claimant, _ := store.Commands.attributionWindow("p1", onDiskRoots(root)); claimant != nil {
		t.Fatalf("incomplete window %s still claims drift", claimant.id)
	}

	store.Commands.inventory = real
	forceTestPass(t, store, ctx, root)
	if listed := store.Commands.OpenSessionWindows("p1", "s1"); len(listed) != 0 {
		t.Fatalf("incomplete window survived a completed pass: %+v", listed)
	}
	if !window.IsSettled() {
		t.Fatal("window still unsettled after the pass recorded its drift")
	}
	wantUnattributedEffect(t, newestEffects(t, store, ctx), "gen.txt", CauseUnclaimedCommand)
}

// failingLocks refuses observation locks until the test restores the real port.
type failingLocks struct {
	commandsGitPort
}

func (failingLocks) lockObservations(context.Context, string, []RootSpec) (func(), error) {
	return nil, errPassFailed
}

func TestFailedLockLeavesTheRowUntilTheNextBoot(t *testing.T) {
	ledger := openDiskLedger(t)
	store, ctx, root := ledger.store, context.Background(), ledger.root
	loseInventoryCoverage(store, root)

	repochangetest.Acquire(t)
	window := openTestWindow(t, store, ctx, root, "make")
	real := store.Commands.git
	store.Commands.git = failingLocks{real}
	if err := window.Close(ctx); !errors.Is(err, errPassFailed) {
		t.Fatalf("close = %v, want the lock failure", err)
	}
	if window.IsSettled() {
		t.Fatal("a failed lock reported settled")
	}
	store.Commands.git = real
	row, err := store.queries.GetSourceCommandWindow(ctx, window.ID)
	testutil.FailErr(t, "read window row", err)
	if row.State != string(api.SourceCommandWindowRunning) {
		t.Fatalf("row after failed lock = %+v, want it still running", row)
	}
	forceTestPass(t, store, ctx, root)
	if listed := store.Commands.OpenSessionWindows("p1", "s1"); len(listed) != 0 {
		t.Fatalf("a completed pass left it listed: %+v", listed)
	}
	testutil.FailErr(t, "boot recovery", New(ledger.sqlDB, ledger.contentDir, Timing{}).Commands.RecoverInterruptedWindows(ctx))
	if _, err := store.queries.GetSourceCommandWindow(ctx, window.ID); err == nil {
		t.Fatal("quiet window's row survived the next boot's recovery")
	}
}

func TestFailedGracePassListsAsIncompleteAndClearsOnTheNextPass(t *testing.T) {

	repochangetest.Acquire(t)
	store, ctx, root := openLedgerOnDisk(t)
	loseInventoryCoverage(store, root)
	writeRootFile(t, root, "seed.txt", "seed\n")
	window, release := programWindow(t, store, ctx, root)
	writeRootFile(t, root, "gen.txt", "generated\n")
	real := store.Commands.inventory
	store.Commands.inventory = failingInventory{real}
	release()
	awaitIdle(t, window)
	if listed := store.Commands.OpenSessionWindows("p1", "s1"); len(listed) != 1 || !listed[0].Incomplete || listed[0].Closing {
		t.Fatalf("open windows = %+v, want it incomplete and not closing", listed)
	}
	// Closing pays one more attempt, which fails too.
	if err := window.Close(ctx); !errors.Is(err, errPassFailed) {
		t.Fatalf("close = %v, want the pass failure", err)
	}
	if window.IsSettled() {
		t.Fatal("window settled with its drift still unrecorded")
	}
	store.Commands.inventory = real
	forceTestPass(t, store, ctx, root)
	if listed := store.Commands.OpenSessionWindows("p1", "s1"); len(listed) != 0 {
		t.Fatalf("open windows after a completed pass = %+v", listed)
	}
	wantUnattributedEffect(t, newestEffects(t, store, ctx), "gen.txt", CauseUnclaimedCommand)
}

// gatedInventory holds passes until the test releases them, and runs during
// inside each held pass.
type gatedInventory struct {
	commandsInventoryPort
	release  chan struct{}
	entered  chan struct{}
	during   func()
	passes   atomic.Int32
	canceled atomic.Bool
}

func (g *gatedInventory) EnsureInventory(ctx context.Context, req InventoryRequest) error {
	g.passes.Add(1)
	if g.entered != nil {
		g.entered <- struct{}{}
	}
	<-g.release
	if g.during != nil {
		g.during()
	}
	g.canceled.Store(ctx.Err() != nil)
	return g.commandsInventoryPort.EnsureInventory(ctx, req)
}

// Retention running out costs a file's before-image and not its attribution: a
// rewrite of an unretained file reports no captured content and cannot restore,
// and a retained one diffs exactly.
func TestPartialRetentionLosesOnlyTheBeforeImage(t *testing.T) {
	ledger := openDiskLedger(t)
	store, ctx, root := ledger.store, context.Background(), ledger.root
	contents := map[string]string{"a.txt": "before a\n", "b.txt": "before b\n"}
	for path, content := range contents {
		writeRootFile(t, root, path, content)
	}
	store.Commands.retention.files = 1
	partial := openTestWindow(t, store, ctx, root, "make")
	pins := windowPins(t, store, ctx, partial)
	if len(pins) != 1 {
		t.Fatalf("pins with room for one = %d", len(pins))
	}
	retained, unretained := "a.txt", "b.txt"
	if !pins[sourceblob.ContentSHA([]byte(contents[retained]))] {
		retained, unretained = unretained, retained
	}

	for path := range contents {
		writeRootFile(t, root, path, "after\n")
	}
	deliverWrites(ctx, root, "a.txt", "b.txt")
	closeAndSettle(t, ctx, partial)
	testutil.FailErr(t, "reclaim unreferenced objects", store.Retention.SweepBlobs(ctx))
	walk, err := store.Walk.QueryWalk(ctx, "p1", Baseline{Kind: BaselineSession, SessionID: "s1"}, 50, 0, CommitLens{})
	testutil.FailErr(t, "query walk", err)
	effects := effectsByPath(walk)

	kept, err := store.Comparisons.CompareEffect(ctx, "p1", effects[retained].ID)
	testutil.FailErr(t, "compare retained file", err)
	if effects[retained].CommandWindowID != partial.ID || kept.Before.Content != contents[retained] || kept.After.Content != "after\n" {
		t.Fatalf("retained comparison = %+v, effect = %+v", kept, effects[retained])
	}
	lost, err := store.Comparisons.CompareEffect(ctx, "p1", effects[unretained].ID)
	testutil.FailErr(t, "compare unretained file", err)
	if effects[unretained].CommandWindowID != partial.ID || lost.Before.Availability != api.SourceContentAvailabilityNotCaptured || lost.Before.Content != "" {
		t.Fatalf("unretained comparison = %+v, effect = %+v", lost, effects[unretained])
	}
	if _, err := store.History.ReadRestorableVersion(ctx, "p1", lost.Before.VersionID); !errors.Is(err, ErrVersionUnavailable) {
		t.Fatalf("restore of an unretained before-image = %v, want ErrVersionUnavailable", err)
	}
}

// What an earlier open stored is pinned as it is, so later opens resume instead of
// paying to read and store it again.
func TestRetentionPinsStoredObjectsWithoutStoringThemAgain(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	writeRootFile(t, root, "a.txt", "before a\n")
	closeAndSettle(t, ctx, openTestWindow(t, store, ctx, root, "make"))

	// A second store would overwrite this mark.
	sha := sourceblob.ContentSHA([]byte("before a\n"))
	const marked = 987654
	_, err := store.sqlDB.ExecContext(ctx, `UPDATE source_blob_objects SET stored_size = ? WHERE sha256 = ?`, marked, sha)
	testutil.FailErr(t, "mark the stored object", err)
	resumed := openTestWindow(t, store, ctx, root, "make again")
	if pins := windowPins(t, store, ctx, resumed); !pins[sha] {
		t.Fatalf("resumed pins = %v, want the stored object", pins)
	}
	object, err := store.queries.GetSourceBlobObject(ctx, sha)
	testutil.FailErr(t, "read the stored object", err)
	if object.StoredSize != marked {
		t.Fatalf("stored size = %d, the object was stored again", object.StoredSize)
	}
	closeAndSettle(t, ctx, resumed)
}

// What a window holds is stored at every point: a batch that fails leaves none of
// its files held, so the next start keeps them.
func TestAFailedRetentionBatchIsKeptByTheNextStart(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	const files = sourceblob.PutTogether + 20
	for i := range files {
		writeRootFile(t, root, fmt.Sprintf("f%03d.txt", i), fmt.Sprintf("before %d\n", i))
	}
	start, err := store.Commands.anchorStart(ctx, "p1", onDiskRoots(root))
	testutil.FailErr(t, "anchor the start", err)
	refused := sourceblob.ContentSHA([]byte(fmt.Sprintf("before %d\n", files-1)))
	_, err = store.sqlDB.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER refuse_object BEFORE INSERT ON source_blob_objects
		WHEN NEW.sha256 = '%s' BEGIN SELECT RAISE(ABORT, 'refused'); END`, refused))
	testutil.FailErr(t, "create trigger", err)
	window, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", OutsideOnly: true, Outside: []OutsideRootSpec{{Path: t.TempDir()}},
		SessionID: "s1", Turn: 3, ToolCallID: "call-1", ToolName: "command", CommandLine: "make",
	})
	testutil.FailErr(t, "open command window", err)
	if err := store.Commands.retention.Retain(ctx, window.window, windowStart{snapshotID: start}); err == nil {
		t.Fatal("retention reported success with an object's record refused")
	}
	if pins := windowPins(t, store, ctx, window); len(pins) != sourceblob.PutTogether {
		t.Fatalf("held after the failure = %d, want the first batch of %d", len(pins), sourceblob.PutTogether)
	}
	_, err = store.sqlDB.ExecContext(ctx, `DROP TRIGGER refuse_object`)
	testutil.FailErr(t, "drop trigger", err)
	testutil.FailErr(t, "retain again", store.Commands.retention.Retain(ctx, window.window, windowStart{snapshotID: start}))
	pins := windowPins(t, store, ctx, window)
	if len(pins) != files {
		t.Fatalf("held = %d, want %d", len(pins), files)
	}
	for sha := range pins {
		_, err := store.Content.GetSHA(sha)
		testutil.FailErr(t, "read a kept content", err)
	}
	closeAndSettle(t, ctx, window)
}

// Recovery reports its failure and can run again; until it has succeeded no window
// opens, because a later recovery would interrupt that window's live row.
func TestFailedWindowRecoveryReportsAndRetriesBeforeAnyWindowOpens(t *testing.T) {
	ledger := openDiskLedger(t)
	store, ctx, root := ledger.store, context.Background(), ledger.root
	orphan := openTestWindow(t, store, ctx, root, "npm run dev")
	writeRootFile(t, root, "public/bundle.js", "//\n")
	deliverWrites(ctx, root, "public/bundle.js")
	forceTestPass(t, store, ctx, root)

	fresh := New(ledger.sqlDB, ledger.contentDir, Timing{})
	setWindowTimer(fresh.Commands, func() <-chan time.Time { return time.After(0) })
	fresh.Commands.startQuietWait = 0
	_, err := ledger.sqlDB.ExecContext(ctx, `CREATE TRIGGER refuse_recovery BEFORE UPDATE ON source_command_windows BEGIN SELECT RAISE(ABORT, 'recovery refused'); END`)
	testutil.FailErr(t, "create trigger", err)
	if err := fresh.Commands.RecoverInterruptedWindows(ctx); err == nil {
		t.Fatal("recovery reported success with its write refused")
	}
	if window, err := fresh.Commands.OpenCommandWindow(ctx, CommandWindowInput{ProjectID: "p1", Roots: onDiskRoots(root), SessionID: "s2", ToolName: "command"}); err == nil {
		t.Fatalf("window %s opened with recovery still owed", window.ID)
	}
	var fromTheOpen int
	testutil.FailErr(t, "count rows", ledger.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM source_command_windows WHERE session_id = 's2'`).Scan(&fromTheOpen))
	if fromTheOpen != 0 {
		t.Fatalf("rows from the refused open = %d", fromTheOpen)
	}
	_, err = ledger.sqlDB.ExecContext(ctx, `DROP TRIGGER refuse_recovery`)
	testutil.FailErr(t, "drop trigger", err)
	row, err := fresh.queries.GetSourceCommandWindow(ctx, orphan.ID)
	testutil.FailErr(t, "read orphan window", err)
	if row.State != string(api.SourceCommandWindowRunning) {
		t.Fatalf("orphan after failed recovery = %+v", row)
	}
	testutil.FailErr(t, "retry recovery", fresh.Commands.RecoverInterruptedWindows(ctx))
	row, err = fresh.queries.GetSourceCommandWindow(ctx, orphan.ID)
	testutil.FailErr(t, "read orphan window", err)
	if row.State != string(api.SourceCommandWindowInterrupted) {
		t.Fatalf("orphan after retry = %+v, want interrupted", row)
	}

	// A window opened after recovery survives another call: the retry is spent.
	live := openSessionWindow(t, fresh, ctx, root, "s2")
	testutil.FailErr(t, "recovery after success", fresh.Commands.RecoverInterruptedWindows(ctx))
	if row, err := fresh.queries.GetSourceCommandWindow(ctx, live.ID); err != nil || row.State != string(api.SourceCommandWindowRunning) {
		t.Fatalf("live window after a later recovery = %+v, %v", row, err)
	}
	testutil.FailErr(t, "close live window", live.Close(ctx))
}
