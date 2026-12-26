package workspace

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

type copyTestBudget struct {
	mu   sync.Mutex
	held int64
}

func (b *copyTestBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n <= 0 || b.held+n > 256<<20 {
		return nil, shell.ErrQuota
	}
	b.held += n
	return sync.OnceFunc(func() {
		b.mu.Lock()
		b.held -= n
		b.mu.Unlock()
	}), nil
}

type copyTestRegistry struct {
	inv Inventory
}

func (r copyTestRegistry) WithInventory(_ context.Context, fn func(Inventory) error) error {
	return fn(r.inv)
}

func (r copyTestRegistry) WithPeer(ctx context.Context, other Registry, fn func(Inventory, Inventory) error) error {
	peer := other.(copyTestRegistry)
	return r.WithInventory(ctx, func(a Inventory) error {
		return peer.WithInventory(ctx, func(b Inventory) error { return fn(a, b) })
	})
}

type copyTestSource struct{}

func (copyTestSource) Load(context.Context, []string) (relation.Snapshot, error) {
	panic("no source loads at admission")
}
func (copyTestSource) Close() error { return nil }

func assertNoTransferCopies(t *testing.T, dir string, d *Directory) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "read dir", err)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".transfer-copy-") {
			t.Fatalf("leftover transfer copy file %q in %q", e.Name(), dir)
		}
	}
	d.publishMu.Lock()
	reserved := d.usage.reserved
	d.publishMu.Unlock()
	if reserved != 0 {
		t.Fatalf("reserved disk budget = %d, want 0", reserved)
	}
}

func seedLargeTable(t *testing.T, ctx context.Context, f *Frame, e Entry, budget relation.Budget) {
	t.Helper()
	in, err := f.ReviewOperand(e, budget, true)
	testutil.FailErr(t, "review operand", err)
	in.OperationID = "seed-large"
	in.AdmitWrite = func(context.Context, shell.Write) error { return nil }
	in.Args = append(in.Args, `BEGIN;
CREATE TABLE big(id INTEGER PRIMARY KEY, body TEXT);
WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x < 2000)
INSERT INTO big(id, body) SELECT x, printf('row-%04d-%080d', x, x) FROM seq;
COMMIT`)
	if _, err := shell.Run(ctx, in); err != nil {
		t.Fatalf("seed large table: %v", err)
	}
}

// TestExportReadsFromCopyWhileChatWriteCommits verifies that a writing
// statement of the chat commits during an export of a large table, the export
// holds the state from before that write, and the copy is removed afterward.
func TestExportReadsFromCopyWhileChatWriteCommits(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	d := NewDirectory(dir, func() error { return os.Mkdir(dir, 0o700) })
	budget := new(copyTestBudget)
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Errorf("close dir: %v", err)
		}
	})
	reg := copyTestRegistry{inv: Inventory{
		Scope: Scope{Project: "p", Session: "s", Actor: "agent", Principal: "agent"},
		Roots: []Root{{ID: "r1", Label: "src", Variable: "src", Authority: "one", Visible: true}},
	}}
	f, err := d.Capture(ctx, reg, reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	entry := f.Entries()[0]
	seedLargeTable(t, ctx, f, entry, budget)

	// Inspect export at generation 1 before exercising write-during-export.
	review, err := f.Archive(ctx, entry, budget, ArchiveRequest{
		Action: "export", Mode: "inspect", Table: "big", OperationID: "exp-2", Generation: 1,
	})
	testutil.FailErr(t, "inspect export", err)
	genBeforeApply := review.Generation

	// Exercise the real Archive(apply) export path: while Archive holds its
	// snapshot copy and before shell.Export reads it, run a concurrent chat write
	// and COMMIT on the live database.
	var concurrentWriteErr error
	d.afterTransferCopy = func() {
		writeIn, wErr := f.ReviewOperand(entry, budget, true)
		if wErr != nil {
			concurrentWriteErr = wErr
			return
		}
		writeIn.OperationID = "write-while-archive-exporting"
		writeIn.AdmitWrite = func(context.Context, shell.Write) error { return nil }
		writeIn.Args = append(writeIn.Args, "INSERT INTO big(id, body) VALUES (10000, 'during-export')")
		_, concurrentWriteErr = shell.Run(ctx, writeIn)
	}
	applied, err := f.Archive(ctx, entry, budget, ArchiveRequest{
		Action: "export", Mode: "apply", Table: "big", OperationID: "exp-2", Generation: genBeforeApply, Digest: review.Digest,
	})
	d.afterTransferCopy = nil
	testutil.FailErr(t, "archive export apply", err)
	defer applied.Close()
	if concurrentWriteErr != nil {
		t.Fatalf("chat write during Archive export failed: %v", concurrentWriteErr)
	}
	if len(applied.Image) == 0 {
		t.Fatal("Archive export returned empty image")
	}
	// Open the exported SQLite image and verify it reflects the pre-write copy
	// (no row 10000), while the live database committed row 10000.
	secret, err := f.archiveKey(ctx, []string{entry.Key}, false)
	testutil.FailErr(t, "archive key", err)
	_, rawImage, err := shell.OpenTransfer(applied.Image, secret)
	testutil.FailErr(t, "open exported transfer", err)
	imgPath := filepath.Join(t.TempDir(), "exported.sqlite")
	testutil.FailErr(t, "write exported image", os.WriteFile(imgPath, rawImage, 0o600))
	db, err := sql.Open("sqlite", imgPath)
	testutil.FailErr(t, "open exported image", err)
	var copyHas int
	testutil.FailErr(t, "query exported image", db.QueryRowContext(ctx, "SELECT COUNT(*) FROM big WHERE id=10000").Scan(&copyHas))
	testutil.FailErr(t, "close exported image", db.Close())
	if copyHas != 0 {
		t.Fatalf("exported Archive image saw concurrent write: count=%d want 0", copyHas)
	}

	// Verify the live database has row 10000 (generation advanced).
	liveIn, err := f.ReviewOperand(entry, budget, true)
	testutil.FailErr(t, "live operand", err)
	liveIn.Args = append(liveIn.Args, "SELECT COUNT(*) FROM big WHERE id=10000")
	var liveOut bytes.Buffer
	liveIn.Stdout = &liveOut
	if _, err := shell.Run(ctx, liveIn); err != nil {
		t.Fatalf("read live db: %v", err)
	}
	if !strings.Contains(liveOut.String(), "1") {
		t.Fatalf("live database missing committed write (gen before=%d): %q", genBeforeApply, liveOut.String())
	}
	assertNoTransferCopies(t, dir, d)
}

// TestHandoffReadsFromCopyWhileSourceWriteCommits verifies that a writing
// statement on the source database commits during Handoff, the destination
// receives the pre-write state, and the temporary copy is removed afterward.
func TestHandoffReadsFromCopyWhileSourceWriteCommits(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	mountDir := t.TempDir()
	d := NewDirectory(dir, func() error { return os.Mkdir(dir, 0o700) })
	budget := new(copyTestBudget)
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Errorf("close dir: %v", err)
		}
	})
	openActor := func(actor string) (*Frame, shell.Invocation, Entry) {
		reg := copyTestRegistry{inv: Inventory{
			Scope: Scope{Project: "p", Session: "s", Actor: actor, Principal: actor},
			Roots: []Root{{ID: "r1", Label: "src", Variable: "src", Authority: "one", Visible: true}},
		}}
		frame, err := d.Capture(ctx, reg, reg.inv.Scope)
		testutil.FailErr(t, "capture "+actor, err)
		b, err := frame.StoredBroker(mountDir, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
			return copyTestSource{}, copyTestSource{}, nil
		})
		testutil.FailErr(t, "broker "+actor, err)
		e := frame.Entries()[0]
		in := shell.Invocation{
			Args:       []string{filepath.Join(mountDir, e.Name)},
			Broker:     b,
			Budget:     budget,
			AdmitWrite: func(context.Context, shell.Write) error { return nil },
		}
		return frame, in, e
	}
	srcFrame, fromIn, srcEntry := openActor("worker")
	_, toIn, dstEntry := openActor("parent")
	seedLargeTable(t, ctx, srcFrame, srcEntry, budget)

	toIn.OperationID = "handoff-op"
	admitCalls := 0
	_, err := Handoff(ctx, fromIn, toIn, Assignment{
		ID: "assign-1", Table: "big", As: "copied_big",
		From: srcEntry.Key, To: dstEntry.Key,
		Project: "p", SourceSession: "worker", DestinationSession: "parent",
		Input: 1, Output: 0,
		Guard: func(_ context.Context, fn func() error) error { return fn() },
		Admit: func(ctx context.Context, fn func() error) error {
			admitCalls++
			if admitCalls == 2 {
				// Run a source write after Handoff has taken its snapshot copy and
				// is committing the copied table to the destination.
				wIn, wErr := srcFrame.ReviewOperand(srcEntry, budget, true)
				if wErr != nil {
					return wErr
				}
				wIn.OperationID = "src-write-during-handoff"
				wIn.AdmitWrite = func(context.Context, shell.Write) error { return nil }
				wIn.Args = append(wIn.Args, "INSERT INTO big(id, body) VALUES (8888, 'after-handoff')")
				if _, wErr = shell.Run(ctx, wIn); wErr != nil {
					return wErr
				}
			}
			return fn()
		},
	})
	testutil.FailErr(t, "handoff", err)

	// Destination must hold the 2000 pre-write rows (without 8888).
	checkDst := toIn
	checkDst.OperationID = ""
	checkDst.Args = append(append([]string(nil), toIn.Args...), "SELECT COUNT(*), SUM(CASE WHEN id=8888 THEN 1 ELSE 0 END) FROM copied_big")
	var dstOut bytes.Buffer
	checkDst.Stdout = &dstOut
	if _, err := shell.Run(ctx, checkDst); err != nil {
		t.Fatalf("read destination: %v", err)
	}
	if !strings.Contains(dstOut.String(), "2000|0") {
		t.Fatalf("destination copy = %q, want 2000|0", dstOut.String())
	}
	assertNoTransferCopies(t, dir, d)
}

// TestTransferCopyRemovedOnFailureCancellationAndBudgetEnforcement verifies
// cleanup and chat disk-budget accounting on failure, cancellation, and quota.
func TestTransferCopyRemovedOnFailureCancellationAndBudgetEnforcement(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	d := NewDirectory(dir, func() error { return os.Mkdir(dir, 0o700) })
	budget := new(copyTestBudget)
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Errorf("close dir: %v", err)
		}
	})
	reg := copyTestRegistry{inv: Inventory{
		Scope: Scope{Project: "p", Session: "s", Actor: "agent", Principal: "agent"},
		Roots: []Root{{ID: "r1", Label: "src", Variable: "src", Authority: "one", Visible: true}},
	}}
	f, err := d.Capture(ctx, reg, reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	entry := f.Entries()[0]
	seedLargeTable(t, ctx, f, entry, budget)

	t.Run("failure removes copy", func(t *testing.T) {
		if _, err := f.Archive(ctx, entry, budget, ArchiveRequest{
			Action: "export", Mode: "inspect", Table: "no_such_table", OperationID: "exp-fail", Generation: 1,
		}); err == nil {
			t.Fatal("expected error exporting missing table")
		}
		assertNoTransferCopies(t, dir, d)
	})

	t.Run("cancellation removes copy", func(t *testing.T) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := f.Archive(canceled, entry, budget, ArchiveRequest{
			Action: "export", Mode: "inspect", Table: "big", OperationID: "exp-cancel", Generation: 1,
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled export error = %v want context.Canceled", err)
		}
		assertNoTransferCopies(t, dir, d)
	})

	t.Run("budget counts copy and refuses when full", func(t *testing.T) {
		d.publishMu.Lock()
		d.usage.reserved = SessionBytes - 1
		d.publishMu.Unlock()
		defer func() {
			d.publishMu.Lock()
			d.usage.reserved = 0
			d.publishMu.Unlock()
		}()
		if _, _, err := d.snapshotSource(ctx, entry.Key); !errors.Is(err, shell.ErrQuota) {
			t.Fatalf("snapshotSource over budget error = %v want ErrQuota", err)
		}
		entries, err := os.ReadDir(dir)
		testutil.FailErr(t, "read dir", err)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".transfer-copy-") {
				t.Fatalf("leftover transfer copy file %q after quota refusal", e.Name())
			}
		}
	})
}

// TestConcurrentFirstWriteOpenersSettleWithBusy verifies that two commands
// opening a brand-new chat database for writing at the same time settle cleanly
// with one opener and one ErrBusy rather than colliding on activation insert.
func TestConcurrentFirstWriteOpenersSettleWithBusy(t *testing.T) {
	ctx := t.Context()
	for round := range 20 {
		dir := filepath.Join(t.TempDir(), "private")
		d := NewDirectory(dir, func() error { return os.Mkdir(dir, 0o700) })
		reg := copyTestRegistry{
			inv: Inventory{
				Scope: Scope{Project: "proj", Session: "sess", Actor: "actor", Principal: "principal"},
				Roots: []Root{{ID: "r1", Label: "app", Variable: "app", Authority: "auth-1", Visible: true}},
			},
		}
		f, err := d.Capture(ctx, reg, reg.inv.Scope)
		testutil.FailErr(t, "capture", err)
		entry := f.Entries()[0]
		in, err := f.ReviewOperand(entry, new(copyTestBudget), true)
		testutil.FailErr(t, "review operand", err)

		start := make(chan struct{})
		type result struct {
			lease *shell.Lease
			err   error
		}
		results := make(chan result, 2)
		for range 2 {
			go func() {
				<-start
				lease, openErr := in.Broker.Open(ctx, in.Args[0], false)
				results <- result{lease: lease, err: openErr}
			}()
		}
		close(start)

		r1, r2 := <-results, <-results
		var leases []*shell.Lease
		var errs []error
		for _, r := range []result{r1, r2} {
			if r.lease != nil {
				leases = append(leases, r.lease)
			}
			if r.err != nil {
				errs = append(errs, r.err)
			}
		}
		for _, l := range leases {
			testutil.FailErr(t, "close lease", l.Close())
		}
		testutil.FailErr(t, "close dir", d.Close())

		if len(leases) != 1 || len(errs) != 1 || !errors.Is(errs[0], ErrBusy) {
			t.Fatalf("round %d: got %d leases and errs=%v, want 1 lease and 1 ErrBusy", round, len(leases), errs)
		}
	}
}

// TestOrphanTransferCopiesAreSweptAndUnremovableStaysCounted verifies that
// leftover .transfer-copy-* files (with -wal, -shm, -journal) from a stopped
// process are swept on open while owned copies of running transfers stay intact,
// and unremovable bytes remain counted in the chat's disk budget.
func TestOrphanTransferCopiesAreSweptAndUnremovableStaysCounted(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	d1 := NewDirectory(dir, func() error { return os.Mkdir(dir, 0o700) })
	reg := copyTestRegistry{
		inv: Inventory{
			Scope: Scope{Project: "proj", Session: "sess", Actor: "actor", Principal: "principal"},
			Roots: []Root{{ID: "r1", Label: "app", Variable: "app", Authority: "auth-1", Visible: true}},
		},
	}
	f1, err := d1.Capture(ctx, reg, reg.inv.Scope)
	testutil.FailErr(t, "capture 1", err)
	e1 := f1.Entries()[0]
	in1, err := f1.ReviewOperand(e1, new(copyTestBudget), true)
	testutil.FailErr(t, "review 1", err)
	in1.OperationID = "seed-orphan"
	in1.AdmitWrite = func(context.Context, shell.Write) error { return nil }
	in1.Args = append(in1.Args, "CREATE TABLE notes(id INTEGER); INSERT INTO notes VALUES(1)")
	_, err = shell.Run(ctx, in1)
	testutil.FailErr(t, "seed db", err)
	testutil.FailErr(t, "close d1", d1.Close())

	// Simulate leftover copy + sidecars from a stopped process.
	for _, name := range []string{
		".transfer-copy-orphan",
		".transfer-copy-orphan-wal",
		".transfer-copy-orphan-shm",
		".transfer-copy-orphan-journal",
	} {
		testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(dir, name), []byte("leftover"), 0o600))
	}

	// Opening a fresh Directory sweeps all four unowned leftovers.
	d2 := NewDirectory(dir, func() error { return os.Mkdir(dir, 0o700) })
	t.Cleanup(func() { testutil.FailErr(t, "close d2", d2.Close()) })
	f2, err := d2.Capture(ctx, reg, reg.inv.Scope)
	testutil.FailErr(t, "capture 2", err)
	assertNoTransferCopies(t, dir, d2)

	// An active copy owned by a running transfer must NOT be swept.
	copyPath, cleanup, err := d2.snapshotSource(ctx, f2.Entries()[0].Key)
	testutil.FailErr(t, "snapshot active", err)
	d2.sweepOrphanTransferCopies()
	d2.publishMu.Lock()
	auditErr := d2.audit(ctx)
	d2.publishMu.Unlock()
	testutil.FailErr(t, "audit with active copy", auditErr)
	if _, err := os.Lstat(copyPath); err != nil {
		cleanup()
		t.Fatalf("active owned copy was removed: %v", err)
	}
	cleanup()
	assertNoTransferCopies(t, dir, d2)

	// Failed removal must keep remaining bytes counted in d2.usage.total.
	d2.publishMu.Lock()
	beforeTotal := d2.usage.total
	d2.usage.reserved += 4096
	d2.publishMu.Unlock()
	d2.releaseCopyBudget(".transfer-copy-stuck", 4096, 4096)
	d2.publishMu.Lock()
	afterTotal := d2.usage.total
	afterReserved := d2.usage.reserved
	d2.publishMu.Unlock()
	if afterReserved != 0 || afterTotal != beforeTotal+4096 {
		t.Fatalf("after failed removal: total=%d (want %d) reserved=%d (want 0)", afterTotal, beforeTotal+4096, afterReserved)
	}
}
