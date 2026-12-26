package shell_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	_ "modernc.org/sqlite"
)

func execStagedSQL(t *testing.T, h *publishHarness, stage shell.Staging, stmts ...string) {
	t.Helper()
	sb := stageOnlyBroker{Broker: h.broker, operand: h.operand, stage: stage}
	r, err := shell.OpenStaged(t.Context(), shell.Invocation{
		Args:   []string{h.operand},
		Broker: sb,
		Budget: h.budget,
	})
	testutil.FailErr(t, "open staged", err)
	for _, stmt := range stmts {
		switch strings.ToUpper(strings.TrimSpace(stmt)) {
		case "COMMIT":
			testutil.FailErr(t, "commit", r.Commit())
		case "ROLLBACK":
			testutil.FailErr(t, "rollback", r.Rollback())
		default:
			cur, err := r.Execute(stmt, shell.Parameters{})
			if err != nil {
				_ = r.Close()
				t.Fatalf("staged sql %q: %v", stmt, err)
			}
			if cur != nil {
				_ = cur.Close()
			}
		}
	}
	testutil.FailErr(t, "close reader", r.Close())
}

// TestStagedReviewBindsEveryEffect verifies that approval binds every
// normalized effect (rows outside the capped review sample, sqlite_sequence
// values, and file effects), not just the capped sample shown for review.
func TestStagedReviewBindsEveryEffect(t *testing.T) {
	seed := "CREATE TABLE entries(id INTEGER PRIMARY KEY AUTOINCREMENT, body TEXT)"
	const totalRows = shell.ReviewSampleLimit + 15

	buildStage := func(t *testing.T) (*publishHarness, shell.Staging, shell.PublishStagedRequest, *shell.PreparedStagedPublish) {
		t.Helper()
		h := newPublishHarness(t, seed)
		stage, err := h.stager.Stage(t.Context(), h.operand)
		testutil.FailErr(t, "stage", err)
		t.Cleanup(func() { _ = stage.Close() })

		stmts := make([]string, 0, totalRows+2)
		stmts = append(stmts, "BEGIN")
		for i := 1; i <= totalRows; i++ {
			stmts = append(stmts, fmt.Sprintf("INSERT INTO entries(body) VALUES('row-%02d')", i))
		}
		stmts = append(stmts, "COMMIT")
		execStagedSQL(t, h, stage, stmts...)

		req := shell.PublishStagedRequest{
			Invocation: shell.Invocation{
				Args:        []string{h.operand},
				Broker:      h.broker,
				Budget:      h.budget,
				OperationID: "review-full-digest",
				AdmitWrite:  func(context.Context, shell.Write) error { return nil },
			},
			Stage: stage,
			FileEffects: []shell.StagedFileEffect{
				{Op: "write", RootID: "visible", Path: "notes/out.txt", Content: []byte("initial-file")},
			},
		}
		prep, err := shell.PreflightStaged(t.Context(), req)
		testutil.FailErr(t, "preflight", err)
		if len(prep.Summary.Review.Sample) != 1 {
			t.Fatalf("sample tables = %d, want 1", len(prep.Summary.Review.Sample))
		}
		sample := prep.Summary.Review.Sample[0]
		if sample.SampledRows != shell.ReviewSampleLimit || sample.TotalRows != totalRows || !sample.Truncated {
			t.Fatalf("sample = %+v, want sampled=%d total=%d truncated=true", sample, shell.ReviewSampleLimit, totalRows)
		}
		if prep.Summary.Destructive {
			t.Fatal("inserted rows are reported as destructive")
		}
		return h, stage, req, prep
	}

	t.Run("row outside sample requires fresh review", func(t *testing.T) {
		h, stage, req, prep := buildStage(t)
		// Mutate row #22, strictly outside the 10-row review sample.
		execStagedSQL(t, h, stage, "UPDATE entries SET body='mutated-outside-sample' WHERE id=22")
		_, _, err := shell.CommitStaged(t.Context(), req, prep)
		if err == nil || shell.Kind(err) != shell.ReviewDenied {
			t.Fatalf("CommitStaged after out-of-sample row edit = %v (kind=%q), want ReviewDenied", err, shell.Kind(err))
		}
		if got := countRows(t, h.committed, "entries"); got != 0 {
			t.Fatalf("destination rows = %d after refused commit, want 0", got)
		}
	})

	t.Run("sqlite_sequence change requires fresh review", func(t *testing.T) {
		h, stage, req, prep := buildStage(t)
		// Advance sqlite_sequence by inserting and deleting a row so table rows stay identical.
		execStagedSQL(t, h, stage,
			"INSERT INTO entries(body) VALUES('ephemeral')",
			fmt.Sprintf("DELETE FROM entries WHERE id=%d", totalRows+1),
		)
		_, _, err := shell.CommitStaged(t.Context(), req, prep)
		if err == nil || shell.Kind(err) != shell.ReviewDenied {
			t.Fatalf("CommitStaged after sequence mutation = %v (kind=%q), want ReviewDenied", err, shell.Kind(err))
		}
		if got := countRows(t, h.committed, "entries"); got != 0 {
			t.Fatalf("destination rows = %d after refused commit, want 0", got)
		}
	})

	t.Run("file effect change requires fresh review", func(t *testing.T) {
		h, _, req, prep := buildStage(t)
		req.FileEffects = []shell.StagedFileEffect{
			{Op: "write", RootID: "visible", Path: "notes/out.txt", Content: []byte("tampered-file")},
		}
		_, _, err := shell.CommitStaged(t.Context(), req, prep)
		if err == nil || shell.Kind(err) != shell.ReviewDenied {
			t.Fatalf("CommitStaged after file effect edit = %v (kind=%q), want ReviewDenied", err, shell.Kind(err))
		}
		if got := countRows(t, h.committed, "entries"); got != 0 {
			t.Fatalf("destination rows = %d after refused commit, want 0", got)
		}
	})

	t.Run("unchanged approved effects commit cleanly", func(t *testing.T) {
		h, _, req, prep := buildStage(t)
		_, _, err := shell.CommitStaged(t.Context(), req, prep)
		testutil.FailErr(t, "clean commit", err)
		if got := countRows(t, h.committed, "entries"); got != totalRows {
			t.Fatalf("destination rows = %d, want %d", got, totalRows)
		}
	})
}

type mutatingBroker struct {
	shell.Broker
	revoke    atomic.Bool
	swapRoot  atomic.Bool
	alternate string
}

func (b *mutatingBroker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	l, err := b.Broker.Open(ctx, operand, readonly)
	if err != nil {
		return nil, err
	}
	if b.swapRoot.Load() && b.alternate != "" {
		l.RootID = b.alternate
	}
	origValidate := l.Validate
	l.Validate = func(ctx context.Context) error {
		if b.revoke.Load() {
			return errors.New("grant narrowed")
		}
		if origValidate != nil {
			return origValidate(ctx)
		}
		return nil
	}
	return l, nil
}

// TestStagedReviewBindsBase verifies that a destination write, a narrowed
// grant, or a replaced root between review and commit invalidates approval.
func TestStagedReviewBindsBase(t *testing.T) {
	seed := "CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT); INSERT INTO items VALUES(1,'base')"

	t.Run("destination write between review and commit", func(t *testing.T) {
		h := newPublishHarness(t, seed)
		stage, err := h.stager.Stage(t.Context(), h.operand)
		testutil.FailErr(t, "stage", err)
		defer func() { _ = stage.Close() }()
		execStagedSQL(t, h, stage, "INSERT INTO items VALUES(2,'staged')")

		req := shell.PublishStagedRequest{
			Invocation: shell.Invocation{
				Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "base-dest-write",
				AdmitWrite: func(context.Context, shell.Write) error { return nil },
			},
			Stage: stage,
		}
		prep, err := shell.PreflightStaged(t.Context(), req)
		testutil.FailErr(t, "preflight", err)

		// Concurrent write mutates destination between review and commit.
		res, err := shell.Run(t.Context(), shell.Invocation{
			Args:   []string{h.operand, "INSERT INTO items VALUES(99,'concurrent')"},
			Broker: h.broker, Budget: h.budget, OperationID: "concurrent",
			AdmitWrite: func(context.Context, shell.Write) error { return nil },
		})
		if err != nil || res.Status != 0 {
			t.Fatalf("concurrent write: res=%+v err=%v", res, err)
		}

		_, _, err = shell.CommitStaged(t.Context(), req, prep)
		var ce *shell.ConflictError
		if !errors.As(err, &ce) || ce.Reason != "stale_generation" {
			t.Fatalf("CommitStaged after destination write = %v, want stale_generation conflict", err)
		}
	})

	t.Run("grant narrowed between review and commit", func(t *testing.T) {
		h := newPublishHarness(t, seed)
		mb := &mutatingBroker{Broker: h.broker}
		stage, err := h.stager.Stage(t.Context(), h.operand)
		testutil.FailErr(t, "stage", err)
		defer func() { _ = stage.Close() }()
		execStagedSQL(t, h, stage, "INSERT INTO items VALUES(2,'staged')")

		req := shell.PublishStagedRequest{
			Invocation: shell.Invocation{
				Args: []string{h.operand}, Broker: mb, Budget: h.budget, OperationID: "base-grant-narrow",
				AdmitWrite: func(context.Context, shell.Write) error { return nil },
			},
			Stage: stage,
		}
		prep, err := shell.PreflightStaged(t.Context(), req)
		testutil.FailErr(t, "preflight", err)

		mb.revoke.Store(true)
		if _, _, err := shell.CommitStaged(t.Context(), req, prep); err == nil {
			t.Fatal("CommitStaged succeeded after grant narrowed")
		}
		if got := countRows(t, h.committed, "items"); got != 1 {
			t.Fatalf("destination rows = %d, want 1", got)
		}
	})

	t.Run("root replaced between review and commit", func(t *testing.T) {
		h := newPublishHarness(t, seed)
		mb := &mutatingBroker{Broker: h.broker, alternate: "root-replacement"}
		stage, err := h.stager.Stage(t.Context(), h.operand)
		testutil.FailErr(t, "stage", err)
		defer func() { _ = stage.Close() }()
		execStagedSQL(t, h, stage, "INSERT INTO items VALUES(2,'staged')")

		req := shell.PublishStagedRequest{
			Invocation: shell.Invocation{
				Args: []string{h.operand}, Broker: mb, Budget: h.budget, OperationID: "base-root-swap",
				AdmitWrite: func(context.Context, shell.Write) error { return nil },
			},
			Stage: stage,
		}
		prep, err := shell.PreflightStaged(t.Context(), req)
		testutil.FailErr(t, "preflight", err)

		mb.swapRoot.Store(true)
		_, _, err = shell.CommitStaged(t.Context(), req, prep)
		var ce *shell.ConflictError
		if err == nil || (shell.Kind(err) != shell.Recovery && (!errors.As(err, &ce) || ce.Reason != "root_replaced")) {
			t.Fatalf("CommitStaged after root replacement = %v (kind=%q), want Recovery or root_replaced conflict", err, shell.Kind(err))
		}
		if got := countRows(t, h.committed, "items"); got != 1 {
			t.Fatalf("destination rows = %d after root replacement, want 1", got)
		}
	})
}

// TestStagedReviewScreenedValues verifies that two proposals differing only in
// a screened secret produce different digests and neither review shows the value.
func TestStagedReviewScreenedValues(t *testing.T) {
	seed := "CREATE TABLE secrets(id INTEGER PRIMARY KEY, token TEXT)"
	secretA := "sk-proj-AlphaSecretValue1234567890"
	secretB := "sk-proj-BetaSecretValue0987654321"
	key := []byte("0123456789abcdef0123456789abcdef")

	screener := func(text string) (string, int) {
		out := text
		n := 0
		for _, s := range []string{secretA, secretB} {
			if strings.Contains(out, s) {
				out = strings.ReplaceAll(out, s, "[REDACTED]")
				n++
			}
		}
		return out, n
	}

	propose := func(t *testing.T, secret string) *shell.PreparedStagedPublish {
		t.Helper()
		h := newPublishHarness(t, seed)
		stage, err := h.stager.Stage(t.Context(), h.operand)
		testutil.FailErr(t, "stage", err)
		defer func() { _ = stage.Close() }()
		execStagedSQL(t, h, stage, fmt.Sprintf("INSERT INTO secrets VALUES(1, '%s')", secret))

		req := shell.PublishStagedRequest{
			Invocation: shell.Invocation{
				Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "screened",
				AdmitWrite: func(context.Context, shell.Write) error { return nil },
			},
			Stage:     stage,
			Screen:    screener,
			ScreenKey: key,
			FileEffects: []shell.StagedFileEffect{
				{Op: "write", RootID: "visible", Path: "cfg.env", Content: []byte("API_KEY=" + secret)},
			},
			FileChanges: []shell.ReviewFileChange{{Op: "write", RootID: "visible", Path: "cfg.env", After: "API_KEY=" + secret}},
		}
		prep, err := shell.PreflightStaged(t.Context(), req)
		testutil.FailErr(t, "preflight", err)
		return prep
	}

	pA1 := propose(t, secretA)
	pA2 := propose(t, secretA)
	pB := propose(t, secretB)

	if pA1.Summary.Digest != pA2.Summary.Digest {
		t.Fatalf("identical screened proposals produced different digests: %q vs %q", pA1.Summary.Digest, pA2.Summary.Digest)
	}
	if pA1.Summary.Digest == pB.Summary.Digest {
		t.Fatalf("proposals differing in a screened value collided on digest %q", pA1.Summary.Digest)
	}
	for name, p := range map[string]*shell.PreparedStagedPublish{"A": pA1, "B": pB} {
		if p.Summary.Review.ScreenedCount < 2 {
			t.Fatalf("proposal %s screened_count = %d, want >= 2", name, p.Summary.Review.ScreenedCount)
		}
		blob, err := json.Marshal(p.Summary.Review)
		testutil.FailErr(t, "marshal review", err)
		text := string(blob)
		if strings.Contains(text, secretA) || strings.Contains(text, secretB) {
			t.Fatalf("proposal %s review leaked raw secret: %s", name, text)
		}
	}
}

type cappedBudget struct {
	limit int64
	held  int64
	peak  int64
}

func (b *cappedBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if b.held+n > b.limit {
		return nil, errors.New("budget exceeded")
	}
	b.held += n
	if b.held > b.peak {
		b.peak = b.held
	}
	return func() { b.held -= n }, nil
}

// peakReservation is what a preflight needs at once, measured on the same
// request with room to spare.
func peakReservation(t *testing.T, req shell.PublishStagedRequest) int64 {
	t.Helper()
	roomy := &cappedBudget{limit: 1 << 40}
	req.Invocation.Budget = roomy
	req.Invocation.AdmitWrite = func(context.Context, shell.Write) error { return nil }
	prep, err := shell.PreflightStaged(t.Context(), req)
	testutil.FailErr(t, "measure preflight", err)
	prep.Release()
	return roomy.peak
}

// TestStagedReviewDestructiveCheckpointReservedBeforeApproval verifies that a
// destructive staged change reserves checkpoint capacity before calling
// AdmitWrite and refuses when the checkpoint will not fit.
func TestStagedReviewDestructiveCheckpointReservedBeforeApproval(t *testing.T) {
	seed := "CREATE TABLE docs(id INTEGER PRIMARY KEY, body TEXT); INSERT INTO docs VALUES(1, 'hello world');"
	h := newPublishHarness(t, seed)
	stage, err := h.stager.Stage(t.Context(), h.operand)
	testutil.FailErr(t, "stage", err)
	defer func() { _ = stage.Close() }()
	execStagedSQL(t, h, stage, "DELETE FROM docs WHERE id=1")

	var admitCalls int
	tightReq := shell.PublishStagedRequest{
		Invocation: shell.Invocation{
			Args: []string{h.operand}, Broker: h.broker, OperationID: "ckpt-tight",
			AdmitWrite: func(context.Context, shell.Write) error {
				admitCalls++
				return nil
			},
		},
		Stage: stage,
	}
	peak := peakReservation(t, tightReq)
	tightReq.Invocation.Budget = &cappedBudget{limit: peak - 1}
	if _, err := shell.PreflightStaged(t.Context(), tightReq); err == nil || shell.Kind(err) != shell.BudgetExceeded {
		t.Fatalf("tight checkpoint preflight = %v (kind=%q), want BudgetExceeded", err, shell.Kind(err))
	}
	if admitCalls != 0 {
		t.Fatalf("AdmitWrite called %d times before checkpoint failure, want 0", admitCalls)
	}

	okReq := tightReq
	okReq.Invocation.Budget = h.budget
	okReq.Invocation.OperationID = "ckpt-ok"
	prep, err := shell.PreflightStaged(t.Context(), okReq)
	testutil.FailErr(t, "preflight with sufficient budget", err)
	defer prep.Release()
	if !prep.Summary.Destructive {
		t.Fatalf("deleted rows are not reported as destructive: %+v", prep.Summary.Review)
	}
	if admitCalls != 1 {
		t.Fatalf("AdmitWrite calls = %d, want 1", admitCalls)
	}

	// Verify the reservation is actually held under constrained competing demand
	// until CommitStaged or Release discharges it.
	shared := &cappedBudget{limit: peak}
	heldReq := okReq
	heldReq.Invocation.Budget = shared
	heldReq.Invocation.OperationID = "ckpt-held"
	heldPrep, err := shell.PreflightStaged(t.Context(), heldReq)
	testutil.FailErr(t, "preflight holding checkpoint", err)
	competingBytes := shared.limit
	if _, compErr := shared.Reserve(t.Context(), "competing", competingBytes); compErr == nil {
		heldPrep.Release()
		t.Fatal("competing reservation succeeded while destructive checkpoint reservation should be held")
	}
	heldPrep.Release()
	compRel, compErr := shared.Reserve(t.Context(), "competing", competingBytes)
	testutil.FailErr(t, "competing reservation after discharge", compErr)
	compRel()
}

// TestStagedReviewRowIDIdentity verifies that observable rowid identity is
// bound into the digest for rowid tables even when column values stay equal.
func TestStagedReviewRowIDIdentity(t *testing.T) {
	seed := "CREATE TABLE notes(body TEXT)"
	h := newPublishHarness(t, seed)
	stage, err := h.stager.Stage(t.Context(), h.operand)
	testutil.FailErr(t, "stage", err)
	defer func() { _ = stage.Close() }()
	execStagedSQL(t, h, stage, "INSERT INTO notes(rowid, body) VALUES(1, 'same')")

	req := shell.PublishStagedRequest{
		Invocation: shell.Invocation{
			Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "rowid-bind",
			AdmitWrite: func(context.Context, shell.Write) error { return nil },
		},
		Stage: stage,
	}
	prep, err := shell.PreflightStaged(t.Context(), req)
	testutil.FailErr(t, "preflight", err)
	defer prep.Release()

	// Change only the observable rowid while preserving identical column data.
	execStagedSQL(t, h, stage, "UPDATE notes SET rowid=42 WHERE rowid=1")
	if _, _, err := shell.CommitStaged(t.Context(), req, prep); err == nil || shell.Kind(err) != shell.ReviewDenied {
		t.Fatalf("CommitStaged after rowid change = %v (kind=%q), want ReviewDenied", err, shell.Kind(err))
	}
}

// TestStagedReviewShadowedRowIDAndWithoutRowID verifies that a user column
// named _rowid_ does not shadow the observable rowid identity copied at import
// time, and that genuine WITHOUT ROWID tables produce a distinct digest from
// fully shadowed rowid tables.
func TestStagedReviewShadowedRowIDAndWithoutRowID(t *testing.T) {
	t.Run("user_underscore_rowid_column", func(t *testing.T) {
		seed := "CREATE TABLE shadowed(_rowid_ TEXT, body TEXT)"
		h := newPublishHarness(t, seed)
		stage, err := h.stager.Stage(t.Context(), h.operand)
		testutil.FailErr(t, "stage", err)
		defer func() { _ = stage.Close() }()
		execStagedSQL(t, h, stage, "INSERT INTO shadowed(rowid, _rowid_, body) VALUES(1, 'user-col', 'same')")

		req := shell.PublishStagedRequest{
			Invocation: shell.Invocation{
				Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "shadowed-rowid",
				AdmitWrite: func(context.Context, shell.Write) error { return nil },
			},
			Stage: stage,
		}
		prep, err := shell.PreflightStaged(t.Context(), req)
		testutil.FailErr(t, "preflight shadowed _rowid_", err)
		defer prep.Release()

		// Mutate only the hidden SQLite rowid while leaving user column _rowid_ and body unchanged.
		execStagedSQL(t, h, stage, "UPDATE shadowed SET rowid=99 WHERE rowid=1")
		if _, _, err := shell.CommitStaged(t.Context(), req, prep); err == nil || shell.Kind(err) != shell.ReviewDenied {
			t.Fatalf("CommitStaged after hidden rowid change = %v (kind=%q), want ReviewDenied", err, shell.Kind(err))
		}
	})

	t.Run("fully_shadowed_distinguished_from_without_rowid", func(t *testing.T) {
		runDigest := func(ddl string) string {
			h := newPublishHarness(t, ddl)
			stage, err := h.stager.Stage(t.Context(), h.operand)
			testutil.FailErr(t, "stage", err)
			defer func() { _ = stage.Close() }()
			execStagedSQL(t, h, stage, "INSERT INTO t VALUES('r','u','o','k1')")
			req := shell.PublishStagedRequest{
				Invocation: shell.Invocation{
					Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "distinguish",
					AdmitWrite: func(context.Context, shell.Write) error { return nil },
				},
				Stage: stage,
			}
			prep, err := shell.PreflightStaged(t.Context(), req)
			testutil.FailErr(t, "preflight", err)
			defer prep.Release()
			return prep.Summary.Digest
		}
		dShadowed := runDigest("CREATE TABLE t(rowid TEXT, _rowid_ TEXT, oid TEXT, k TEXT PRIMARY KEY)")
		dWithout := runDigest("CREATE TABLE t(rowid TEXT, _rowid_ TEXT, oid TEXT, k TEXT PRIMARY KEY) WITHOUT ROWID")
		if dShadowed == dWithout {
			t.Fatalf("fully shadowed rowid table and WITHOUT ROWID table collided on digest %q", dShadowed)
		}
	})
}

// TestStagedReviewRetainedAndPeakMemoryBudget verifies that retained sample
// rows and serialized review bytes stay charged to the invocation budget until
// Release/CommitStaged, wide values are bounded, constrained capacity fails
// with BudgetExceeded, and every exit path discharges held memory to zero.
func TestStagedReviewRetainedAndPeakMemoryBudget(t *testing.T) {
	seed := "CREATE TABLE wide(id INTEGER PRIMARY KEY, payload TEXT)"
	h := newPublishHarness(t, seed)
	stage, err := h.stager.Stage(t.Context(), h.operand)
	testutil.FailErr(t, "stage", err)
	defer func() { _ = stage.Close() }()
	wideVal := strings.Repeat("W", 12000)
	for i := 1; i <= 15; i++ {
		execStagedSQL(t, h, stage, fmt.Sprintf("INSERT INTO wide VALUES(%d, '%s')", i, wideVal))
	}

	// Generous budget: retained sample + serialized review stay held until Release.
	okBudget := &cappedBudget{limit: (32 << 20) + (512 << 10)}
	req := shell.PublishStagedRequest{
		Invocation: shell.Invocation{
			Args: []string{h.operand}, Broker: h.broker, Budget: okBudget, OperationID: "mem-ok",
			AdmitWrite: func(context.Context, shell.Write) error { return nil },
		},
		Stage: stage,
	}
	prep, err := shell.PreflightStaged(t.Context(), req)
	testutil.FailErr(t, "preflight wide table", err)
	if okBudget.held <= 0 {
		prep.Release()
		t.Fatalf("expected retained review memory held > 0 while prepared, got %d", okBudget.held)
	}
	if len(prep.Summary.Review.Sample) != 1 || !prep.Summary.Review.Sample[0].Truncated {
		prep.Release()
		t.Fatalf("expected truncated sample for wide rows, got %+v", prep.Summary.Review.Sample)
	}
	for _, row := range prep.Summary.Review.Sample[0].Rows {
		if s, ok := row[1].(string); ok && len(s) > shell.ReviewSampleMaxCellBytes {
			prep.Release()
			t.Fatalf("sampled cell exceeded ReviewSampleMaxCellBytes: %d > %d", len(s), shell.ReviewSampleMaxCellBytes)
		}
	}
	prep.Release()
	if okBudget.held != 0 {
		t.Fatalf("retained memory leaked after Release: held=%d", okBudget.held)
	}

	// Constrained budget fails with BudgetExceeded and releases all reservations.
	tightBudget := &cappedBudget{limit: okBudget.peak - 1}
	tightReq := req
	tightReq.Invocation.Budget = tightBudget
	tightReq.Invocation.OperationID = "mem-tight"
	if _, err := shell.PreflightStaged(t.Context(), tightReq); err == nil || shell.Kind(err) != shell.BudgetExceeded {
		t.Fatalf("tight review preflight = %v (kind=%q), want BudgetExceeded", err, shell.Kind(err))
	}
	if tightBudget.held != 0 {
		t.Fatalf("tight preflight leaked budget on error: held=%d", tightBudget.held)
	}

	// Denial exit also releases all retained memory.
	denyBudget := &cappedBudget{limit: (32 << 20) + (512 << 10)}
	denyReq := req
	denyReq.Invocation.Budget = denyBudget
	denyReq.Invocation.OperationID = "mem-deny"
	denyReq.Invocation.AdmitWrite = func(context.Context, shell.Write) error { return errors.New("denied") }
	if _, err := shell.PreflightStaged(t.Context(), denyReq); err == nil {
		t.Fatal("expected denial error")
	}
	if denyBudget.held != 0 {
		t.Fatalf("denied preflight leaked budget: held=%d", denyBudget.held)
	}
}

// A review charges its working memory as well as the rows. One that does not fit
// fails before it holds anything, and two that share a budget both release it.
func TestStagedReviewPeakScratchAndOverlappingRoots(t *testing.T) {
	escapedWide := strings.Repeat(`"\"\\`+"\n", 5000) // ~25 KiB raw, expands heavily if JSON-escaped
	seed := "CREATE TABLE wide(id INTEGER PRIMARY KEY, body TEXT)"
	h := newPublishHarness(t, seed)
	stage, err := h.stager.Stage(t.Context(), h.operand)
	testutil.FailErr(t, "stage", err)
	defer func() { _ = stage.Close() }()
	execStagedSQL(t, h, stage, fmt.Sprintf("INSERT INTO wide VALUES(1, '%s')", strings.ReplaceAll(escapedWide, "'", "''")))

	// Screening needs several times the raw value, so room for the review
	// without a screen, plus the raw value, is still not enough.
	scratch := shell.PublishStagedRequest{
		Invocation: shell.Invocation{
			Args: []string{h.operand}, Broker: h.broker, OperationID: "scratch-tight",
			AdmitWrite: func(context.Context, shell.Write) error { return nil },
		},
		Stage: stage,
	}
	unscreened := peakReservation(t, scratch)
	scratch.Screen = func(s string) (string, int) { return s, 0 }
	if screened := peakReservation(t, scratch); screened < unscreened+int64(len(escapedWide)) {
		t.Fatalf("screening a %d-byte value reserved %d over %d", len(escapedWide), screened-unscreened, unscreened)
	}
	tightScratch := &cappedBudget{limit: unscreened + int64(len(escapedWide)) - 1}
	scratch.Invocation.Budget = tightScratch
	_, err = shell.PreflightStaged(t.Context(), scratch)
	if err == nil || shell.Kind(err) != shell.BudgetExceeded {
		t.Fatalf("tight scratch preflight = %v (kind=%q), want BudgetExceeded", err, shell.Kind(err))
	}
	if tightScratch.held != 0 {
		t.Fatalf("tight scratch leaked held=%d", tightScratch.held)
	}

	// Bounded streaming succeeds for escaped wide rows without JSON blowup.
	streamBudget := &cappedBudget{limit: (32 << 20) + 120_000}
	streamPrep, err := shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
		Invocation: shell.Invocation{
			Args: []string{h.operand}, Broker: h.broker, Budget: streamBudget, OperationID: "stream-ok",
			AdmitWrite: func(context.Context, shell.Write) error { return nil },
		},
		Stage: stage,
	})
	testutil.FailErr(t, "bounded streaming escaped wide row", err)
	streamPrep.Release()
	if streamBudget.held != 0 {
		t.Fatalf("streaming release leaked held=%d", streamBudget.held)
	}

	// Overlapping roots sharing one constrained budget.
	hA := newPublishHarness(t, seed)
	stageA, err := hA.stager.Stage(t.Context(), hA.operand)
	testutil.FailErr(t, "stage A", err)
	defer func() { _ = stageA.Close() }()
	hB := newPublishHarness(t, seed)
	stageB, err := hB.stager.Stage(t.Context(), hB.operand)
	testutil.FailErr(t, "stage B", err)
	defer func() { _ = stageB.Close() }()
	chunk := strings.Repeat("X", 6000)
	for i := 1; i <= 4; i++ {
		execStagedSQL(t, hA, stageA, fmt.Sprintf("INSERT INTO wide VALUES(%d, '%s')", i, chunk))
		execStagedSQL(t, hB, stageB, fmt.Sprintf("INSERT INTO wide VALUES(%d, '%s')", i, chunk))
	}

	// Measure single-root retained footprint and verify it exceeds the
	// independent retained sample floor (4 sampled rows x 4096B = 16384B) so
	// contention checks cannot mask omitted charges.
	const independentRetainedFloor = 4 * shell.ReviewSampleMaxCellBytes
	probeBudget := &cappedBudget{limit: (32 << 20) + (1 << 20)}
	probePrep, err := shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
		Invocation: shell.Invocation{Args: []string{hA.operand}, Broker: hA.broker, Budget: probeBudget, OperationID: "probe-a", AdmitWrite: func(context.Context, shell.Write) error { return nil }},
		Stage:      stageA,
	})
	testutil.FailErr(t, "probe root A", err)
	retainedA := probeBudget.held
	probePrep.Release()
	if retainedA < independentRetainedFloor || probeBudget.held != 0 {
		t.Fatalf("unexpected probeA retained=%d (want >= %d) afterRelease=%d", retainedA, independentRetainedFloor, probeBudget.held)
	}

	shared := &cappedBudget{limit: probeBudget.peak + retainedA/2}
	prepA, err := shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
		Invocation: shell.Invocation{Args: []string{hA.operand}, Broker: hA.broker, Budget: shared, OperationID: "overlap-a", AdmitWrite: func(context.Context, shell.Write) error { return nil }},
		Stage:      stageA,
	})
	testutil.FailErr(t, "preflight root A on shared budget", err)
	heldAfterA := shared.held

	if _, err := shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
		Invocation: shell.Invocation{Args: []string{hB.operand}, Broker: hB.broker, Budget: shared, OperationID: "overlap-b", AdmitWrite: func(context.Context, shell.Write) error { return nil }},
		Stage:      stageB,
	}); err == nil || shell.Kind(err) != shell.BudgetExceeded {
		prepA.Release()
		t.Fatalf("overlapping root B = %v (kind=%q), want BudgetExceeded", err, shell.Kind(err))
	}
	if shared.held != heldAfterA {
		prepA.Release()
		t.Fatalf("failed root B altered held budget: got %d want %d", shared.held, heldAfterA)
	}

	prepA.Release()
	if shared.held != 0 {
		t.Fatalf("shared budget leaked after releasing root A: held=%d", shared.held)
	}
	prepB, err := shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
		Invocation: shell.Invocation{Args: []string{hB.operand}, Broker: hB.broker, Budget: shared, OperationID: "overlap-b-after", AdmitWrite: func(context.Context, shell.Write) error { return nil }},
		Stage:      stageB,
	})
	testutil.FailErr(t, "preflight root B after root A release", err)
	prepB.Release()
	if shared.held != 0 {
		t.Fatalf("shared budget leaked after releasing root B: held=%d", shared.held)
	}
}

// TestStagedReviewShapeAndMetadataBudget proves independently (without relying
// on the implementation's own reported peak) that wide all-NULL tables, wide
// DDL schemas with long escaped keys, and file effects are accounted before
// allocation and discharged cleanly on every exit.
func TestStagedReviewShapeAndMetadataBudget(t *testing.T) {
	t.Run("many_null_columns_shape_bound", func(t *testing.T) {
		cols := make([]string, 64)
		nulls := make([]string, 64)
		for i := range cols {
			cols[i] = fmt.Sprintf("c%02d TEXT", i)
			nulls[i] = "NULL"
		}
		ddl := "CREATE TABLE nullwide(" + strings.Join(cols, ",") + ")"
		h := newPublishHarness(t, ddl)
		stage, err := h.stager.Stage(t.Context(), h.operand)
		testutil.FailErr(t, "stage nullwide", err)
		defer func() { _ = stage.Close() }()
		execStagedSQL(t, h, stage, "INSERT INTO nullwide VALUES("+strings.Join(nulls, ",")+")")

		// Each column costs its cell even when every value is NULL.
		request := func(h *publishHarness, stage shell.Staging) shell.PublishStagedRequest {
			return shell.PublishStagedRequest{Invocation: shell.Invocation{Args: []string{h.operand}, Broker: h.broker, OperationID: "measure"}, Stage: stage}
		}
		narrow := newPublishHarness(t, "CREATE TABLE nullwide(c00 TEXT)")
		narrowStage, err := narrow.stager.Stage(t.Context(), narrow.operand)
		testutil.FailErr(t, "stage one column", err)
		defer func() { _ = narrowStage.Close() }()
		execStagedSQL(t, narrow, narrowStage, "INSERT INTO nullwide VALUES(NULL)")
		wide := peakReservation(t, request(h, stage))
		if one := peakReservation(t, request(narrow, narrowStage)); wide < one+63*128 {
			t.Fatalf("64 columns reserved %d, one column %d", wide, one)
		}
		tight := &cappedBudget{limit: wide - 1}
		_, err = shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
			Invocation: shell.Invocation{Args: []string{h.operand}, Broker: h.broker, Budget: tight, OperationID: "null-tight", AdmitWrite: func(context.Context, shell.Write) error { return nil }},
			Stage:      stage,
		})
		if err == nil || shell.Kind(err) != shell.BudgetExceeded {
			t.Fatalf("64-NULL tight preflight = %v (kind=%q), want BudgetExceeded", err, shell.Kind(err))
		}
		if tight.held != 0 {
			t.Fatalf("64-NULL tight preflight leaked held=%d", tight.held)
		}

		ok := &cappedBudget{limit: (32 << 20) + 128_000}
		prep, err := shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
			Invocation: shell.Invocation{Args: []string{h.operand}, Broker: h.broker, Budget: ok, OperationID: "null-ok", AdmitWrite: func(context.Context, shell.Write) error { return nil }},
			Stage:      stage,
		})
		testutil.FailErr(t, "64-NULL sufficient preflight", err)
		prep.Release()
		if ok.held != 0 {
			t.Fatalf("64-NULL release leaked held=%d", ok.held)
		}
	})

	t.Run("wide_ddl_long_escaped_keys_and_files", func(t *testing.T) {
		longKey := "tbl_" + strings.Repeat("k", 116)
		var cols []string
		for i := range 24 {
			cols = append(cols, fmt.Sprintf("col_%02d_%s TEXT", i, strings.Repeat("c", 80)))
		}
		ddl := fmt.Sprintf("CREATE TABLE %q(id INTEGER PRIMARY KEY, note TEXT, %s)", longKey, strings.Join(cols, ", "))
		h := newPublishHarness(t, ddl)
		stage, err := h.stager.Stage(t.Context(), h.operand)
		testutil.FailErr(t, "stage wide key", err)
		defer func() { _ = stage.Close() }()
		execStagedSQL(t, h, stage, fmt.Sprintf("INSERT INTO %q(id, note) VALUES(1, 'ok')", longKey))

		files := []shell.StagedFileEffect{
			{Op: "write", RootID: "root-A", Path: "dir/" + strings.Repeat("p", 1024), Content: bytes.Repeat([]byte("A"), 8192)},
		}

		// Tight budget below independent metadata + file effect size (~12 KiB+) must fail.
		request := shell.PublishStagedRequest{
			Invocation: shell.Invocation{Args: []string{h.operand}, Broker: h.broker, OperationID: "measure"},
			Stage:      stage, FileEffects: files,
		}
		tight := &cappedBudget{limit: peakReservation(t, request) - 1}
		_, err = shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
			Invocation:  shell.Invocation{Args: []string{h.operand}, Broker: h.broker, Budget: tight, OperationID: "meta-tight", AdmitWrite: func(context.Context, shell.Write) error { return nil }},
			Stage:       stage,
			FileEffects: files,
		})
		if err == nil || shell.Kind(err) != shell.BudgetExceeded {
			t.Fatalf("wide metadata+files tight preflight = %v (kind=%q), want BudgetExceeded", err, shell.Kind(err))
		}
		if tight.held != 0 {
			t.Fatalf("wide metadata+files tight preflight leaked held=%d", tight.held)
		}

		ok := &cappedBudget{limit: (32 << 20) + 256_000}
		prep, err := shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
			Invocation:  shell.Invocation{Args: []string{h.operand}, Broker: h.broker, Budget: ok, OperationID: "meta-ok", AdmitWrite: func(context.Context, shell.Write) error { return nil }},
			Stage:       stage,
			FileEffects: files,
		})
		testutil.FailErr(t, "wide metadata+files sufficient preflight", err)
		if ok.held <= 0 {
			prep.Release()
			t.Fatalf("expected positive retained balance for wide key+files, got %d", ok.held)
		}
		prep.Release()
		if ok.held != 0 {
			t.Fatalf("wide metadata+files release leaked held=%d", ok.held)
		}
	})
}

// TestStagedReviewRealWriteGateFlow exercises the real workspace.Frame
// WriteGate challenge/pending/grant/deny lifecycle and verifies screened
// review details (sample, resulting rows, file effects) are carried onto the
// pending WriteChallenge without leaking raw secrets.
func TestStagedReviewRealWriteGateFlow(t *testing.T) {
	seed := "CREATE TABLE docs(id INTEGER PRIMARY KEY, body TEXT); INSERT INTO docs VALUES(1, 'keep'), (2, 'drop')"
	private, dir := t.TempDir(), t.TempDir()
	reg := &publishRegistry{inv: workspace.Inventory{
		Scope: workspace.Scope{Project: "proj", Session: "sess-gate", Actor: "coordinator"},
		Roots: []workspace.Root{{ID: "root-A", Label: "src", Authority: "v1", Visible: true}},
	}}
	d := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(t.Context(), reg, reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	b, err := frame.StoredBroker(dir, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		s := &noopSource{}
		return s, s, nil
	})
	testutil.FailErr(t, "broker", err)
	e := frame.Entries()[0]
	h := &publishHarness{
		private: private, dir: dir, broker: b, stager: b.(shell.Stager),
		budget: &noopSource{}, operand: filepath.Join(dir, e.Name), committed: filepath.Join(private, e.Key+".sqlite"),
	}
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args: []string{h.operand, seed}, Broker: h.broker, Budget: h.budget, OperationID: "seed-gate",
		AdmitWrite: func(context.Context, shell.Write) error { return nil },
	})
	if err != nil || res.Status != 0 {
		t.Fatalf("seed: res=%+v err=%v", res, err)
	}

	secret := "sk-proj-GateSecretToken1234567890"
	stage, err := h.stager.Stage(t.Context(), h.operand)
	testutil.FailErr(t, "stage", err)
	defer func() { _ = stage.Close() }()
	execStagedSQL(t, h, stage,
		"DELETE FROM docs WHERE id=2",
		fmt.Sprintf("INSERT INTO docs VALUES(3, '%s')", secret),
	)

	screener := func(text string) (string, int) {
		if strings.Contains(text, secret) {
			return strings.ReplaceAll(text, secret, "[REDACTED]"), 1
		}
		return text, 0
	}

	// Without a gate, a destructive write is not admitted.
	noGateReq := shell.PublishStagedRequest{
		Invocation: shell.Invocation{Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "no-gate"},
		Stage:      stage,
		Screen:     screener,
	}
	if _, err = shell.PreflightStaged(t.Context(), noGateReq); shell.Kind(err) != shell.Admission {
		t.Fatalf("missing gate on destructive write: %v", err)
	}

	// First attempt through real WriteGate posts a pending challenge carrying the screened review.
	gate1 := frame.StagedGate("python")
	gateReq := shell.PublishStagedRequest{
		Invocation: shell.Invocation{
			Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "op-gate",
			AdmitWrite: func(ctx context.Context, w shell.Write) error { return gate1.Admit(ctx, e, w) },
		},
		Stage:  stage,
		Screen: screener,
		FileEffects: []shell.StagedFileEffect{
			{Op: "write", RootID: "visible", Path: "out.txt", Content: []byte("k=" + secret)},
		},
		FileChanges: []shell.ReviewFileChange{
			{Op: "write", RootID: "visible", Path: "out.txt", Before: "old " + secret, After: "k=" + secret, BeforeBytes: int64(len("old " + secret)), AfterBytes: int64(len("k=" + secret))},
			{Op: "write", RootID: "visible", Path: "large.txt", After: strings.Repeat("x", shell.ReviewFilesMaxBytes), AfterBytes: shell.ReviewFilesMaxBytes},
		},
	}
	pendPrep, err := shell.PreflightStaged(t.Context(), gateReq)
	if !errors.Is(err, shell.ErrReviewPending) {
		t.Fatalf("first gate preflight: %v, want a pending review", err)
	}

	pending, err := frame.PendingWrites(t.Context(), e, pendPrep.Summary.BaseGeneration, h.budget)
	testutil.FailErr(t, "pending writes", err)
	if len(pending) != 1 || pending[0].Review == nil {
		t.Fatalf("pending challenges = %+v, want 1 with screened Review", pending)
	}
	ch := pending[0]
	if ch.Impacts[0].Rows != 2 || ch.Impacts[0].ResultingRows != 2 || len(ch.Review.FileChanges) != 2 || len(ch.Review.Sample) != 1 {
		t.Fatalf("challenge missing screened review details: impacts=%+v review=%+v", ch.Impacts, ch.Review)
	}
	if change := ch.Review.FileChanges[0]; change.Before != "old [REDACTED]" || change.After != "k=[REDACTED]" || change.Omitted {
		t.Errorf("shown file change = %+v", change)
	}
	if change := ch.Review.FileChanges[1]; change.After != "" || !change.Omitted || change.AfterBytes != shell.ReviewFilesMaxBytes {
		t.Errorf("a text beyond the limit is not named as left out: %d bytes, omitted=%t", len(change.After), change.Omitted)
	}
	raw, err := json.Marshal(ch.Review)
	testutil.FailErr(t, "marshal challenge review", err)
	if strings.Contains(string(raw), secret) {
		t.Fatalf("challenge review leaked raw secret: %s", string(raw))
	}

	// Grant the exact challenge and retry preflight + commit.
	_, err = frame.DecideWrite(t.Context(), e, ch.Generation, ch.ID, ch.Digest, true, h.budget)
	testutil.FailErr(t, "decide write allow", err)
	gate2 := frame.StagedGate("python")
	gateReq.Invocation.AdmitWrite = func(ctx context.Context, w shell.Write) error { return gate2.Admit(ctx, e, w) }
	grantedPrep, err := shell.PreflightStaged(t.Context(), gateReq)
	testutil.FailErr(t, "preflight after grant", err)
	_, _, err = shell.CommitStaged(t.Context(), gateReq, grantedPrep)
	testutil.FailErr(t, "commit after grant", err)
	if got := countRows(t, h.committed, "docs"); got != 2 {
		t.Fatalf("committed docs rows = %d, want 2", got)
	}
}

func countRows(t *testing.T, dbPath, table string) int {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open sqlite", err)
	defer func() { _ = db.Close() }()
	var n int
	testutil.FailErr(t, "count rows", db.QueryRow("SELECT count(*) FROM "+table).Scan(&n))
	return n
}
