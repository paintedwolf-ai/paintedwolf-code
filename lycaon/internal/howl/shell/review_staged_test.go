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

	"github.com/lycaon/lycaon/internal/howl/schema"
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
		if prep.Summary.Review.Decision != shell.ReviewDecisionUnnecessary {
			t.Fatalf("review decision = %q, want unnecessary for non-destructive write", prep.Summary.Review.Decision)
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
			Args: []string{h.operand}, Broker: h.broker, Budget: &cappedBudget{limit: (32 << 20) + 1024}, OperationID: "ckpt-tight",
			AdmitWrite: func(context.Context, shell.Write) error {
				admitCalls++
				return nil
			},
		},
		Stage: stage,
	}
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
	if !prep.Summary.Destructive || !prep.Summary.Review.CheckpointReserved {
		t.Fatalf("expected destructive=true checkpoint_reserved=true, got %+v", prep.Summary.Review)
	}
	if prep.Summary.Review.Decision != shell.ReviewDecisionGranted {
		t.Fatalf("destructive decision = %q, want granted", prep.Summary.Review.Decision)
	}
	if admitCalls != 1 {
		t.Fatalf("AdmitWrite calls = %d, want 1", admitCalls)
	}

	// Verify the reservation is actually held under constrained competing demand
	// until CommitStaged or Release discharges it.
	shared := &cappedBudget{limit: (32 << 20) + 6000}
	heldReq := okReq
	heldReq.Invocation.Budget = shared
	heldReq.Invocation.OperationID = "ckpt-held"
	heldPrep, err := shell.PreflightStaged(t.Context(), heldReq)
	testutil.FailErr(t, "preflight holding checkpoint", err)
	competingBytes := shared.limit - 2048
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
	tightBudget := &cappedBudget{limit: (32 << 20) + 16000}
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

// TestStagedReviewPeakScratchAndOverlappingRoots proves:
//  1. A tight budget covering raw row bytes but insufficient for screening
//     scratch fails safely with BudgetExceeded before materialization and
//     leaves zero held bytes.
//  2. Wide escaped values succeed via bounded streaming without JSON blowup.
//  3. Two overlapping roots sharing one constrained budget contend on retained
//     + peak memory and release cleanly on every exit.
func TestStagedReviewPeakScratchAndOverlappingRoots(t *testing.T) {
	escapedWide := strings.Repeat(`"\"\\`+"\n", 5000) // ~25 KiB raw, expands heavily if JSON-escaped
	seed := "CREATE TABLE wide(id INTEGER PRIMARY KEY, body TEXT)"
	h := newPublishHarness(t, seed)
	stage, err := h.stager.Stage(t.Context(), h.operand)
	testutil.FailErr(t, "stage", err)
	defer func() { _ = stage.Close() }()
	execStagedSQL(t, h, stage, fmt.Sprintf("INSERT INTO wide VALUES(1, '%s')", strings.ReplaceAll(escapedWide, "'", "''")))

	// Raw input (~25 KiB) fits, but 3x screening scratch (~75 KiB) exceeds budget.
	tightScratch := &cappedBudget{limit: (32 << 20) + 40_000}
	_, err = shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
		Invocation: shell.Invocation{
			Args: []string{h.operand}, Broker: h.broker, Budget: tightScratch, OperationID: "scratch-tight",
			AdmitWrite: func(context.Context, shell.Write) error { return nil },
		},
		Stage:  stage,
		Screen: func(s string) (string, int) { return s, 0 },
	})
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

		// Independent shape floor: 64 columns x 128B = 8192B even with 0 payload bytes.
		tight := &cappedBudget{limit: (32 << 20) + 4096}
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
		longKey := "tbl_" + strings.Repeat("k", 2048)
		ddl := fmt.Sprintf("CREATE TABLE %q(id INTEGER PRIMARY KEY, note TEXT)", longKey)
		h := newPublishHarness(t, ddl)
		stage, err := h.stager.Stage(t.Context(), h.operand)
		testutil.FailErr(t, "stage wide key", err)
		defer func() { _ = stage.Close() }()
		execStagedSQL(t, h, stage, fmt.Sprintf("INSERT INTO %q VALUES(1, 'ok')", longKey))

		files := []shell.StagedFileEffect{
			{Op: "write", RootID: "root-A", Path: "dir/" + strings.Repeat("p", 1024), Content: bytes.Repeat([]byte("A"), 8192)},
		}

		// Tight budget below independent metadata + file effect size (~12 KiB+) must fail.
		tight := &cappedBudget{limit: (32 << 20) + 4096}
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

	// Missing AdmitWrite on a destructive write reports ReviewDecisionRequired.
	noGateReq := shell.PublishStagedRequest{
		Invocation: shell.Invocation{Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "no-gate"},
		Stage:      stage,
		Screen:     screener,
	}
	noGatePrep, err := shell.PreflightStaged(t.Context(), noGateReq)
	if err == nil || noGatePrep.Summary.Review.Decision != shell.ReviewDecisionRequired {
		t.Fatalf("missing gate on destructive write: err=%v decision=%q, want required", err, noGatePrep.Summary.Review.Decision)
	}

	// First attempt through real WriteGate posts a pending challenge carrying the screened review.
	gate1 := frame.WriteGate(e, []string{"python", "op-gate", e.Name})
	gateReq := shell.PublishStagedRequest{
		Invocation: shell.Invocation{
			Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "op-gate",
			AdmitWrite: func(ctx context.Context, w shell.Write) error { return gate1.Admit(ctx, w) },
		},
		Stage:  stage,
		Screen: screener,
		FileEffects: []shell.StagedFileEffect{
			{Op: "write", RootID: "visible", Path: "out.txt", Content: []byte("k=" + secret)},
		},
	}
	pendPrep, err := shell.PreflightStaged(t.Context(), gateReq)
	if err == nil || pendPrep.Summary.Review.Decision != shell.ReviewDecisionPending {
		t.Fatalf("first gate preflight: err=%v decision=%q, want pending", err, pendPrep.Summary.Review.Decision)
	}

	pending, err := frame.PendingWrites(t.Context(), e, pendPrep.Summary.BaseGeneration, h.budget)
	testutil.FailErr(t, "pending writes", err)
	if len(pending) != 1 || pending[0].Review == nil {
		t.Fatalf("pending challenges = %+v, want 1 with screened Review", pending)
	}
	ch := pending[0]
	if ch.Impacts[0].Rows != 2 || ch.Impacts[0].ResultingRows != 2 || len(ch.Review.FileEffects) != 1 || len(ch.Review.Sample) != 1 {
		t.Fatalf("challenge missing screened review details: impacts=%+v review=%+v", ch.Impacts, ch.Review)
	}
	raw, err := json.Marshal(ch.Review)
	testutil.FailErr(t, "marshal challenge review", err)
	if strings.Contains(string(raw), secret) {
		t.Fatalf("challenge review leaked raw secret: %s", string(raw))
	}

	// Grant the exact challenge and retry preflight + commit.
	_, err = frame.DecideWrite(t.Context(), e, ch.Generation, ch.ID, ch.Digest, true, h.budget)
	testutil.FailErr(t, "decide write allow", err)
	gate2 := frame.WriteGate(e, []string{"python", "op-gate", e.Name})
	gateReq.Invocation.AdmitWrite = func(ctx context.Context, w shell.Write) error { return gate2.Admit(ctx, w) }
	grantedPrep, err := shell.PreflightStaged(t.Context(), gateReq)
	testutil.FailErr(t, "preflight after grant", err)
	if grantedPrep.Summary.Review.Decision != shell.ReviewDecisionGranted {
		t.Fatalf("decision after grant = %q, want granted", grantedPrep.Summary.Review.Decision)
	}
	_, _, err = shell.CommitStaged(t.Context(), gateReq, grantedPrep)
	testutil.FailErr(t, "commit after grant", err)
	if got := countRows(t, h.committed, "docs"); got != 2 {
		t.Fatalf("committed docs rows = %d, want 2", got)
	}
}

// TestStagedReviewExcludesRequestTables behaviorally verifies that every
// declared typed intent relation from howl/schema stays outside staged change
// sets and review digests (request-only stages stay empty; mixed transactions
// with an ordinary user table have identical digests with or without intent
// rows; triggers writing any declared intent relation are refused), while
// ordinary tables remain included.
func TestStagedReviewExcludesRequestTables(t *testing.T) {
	objects, err := schema.Objects()
	testutil.FailErr(t, "schema objects", err)
	var intents []schema.Object
	for _, obj := range objects {
		if obj.Kind == schema.Intent {
			intents = append(intents, obj)
		}
	}
	if len(intents) == 0 {
		t.Fatal("expected at least one declared intent table in howl/schema")
	}

	seed := "CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT)"
	for _, intentObj := range intents {
		t.Run(intentObj.Name, func(t *testing.T) {
			// Request-only staged DB: inserting a row into the declared intent table must not enter review.
			hReqOnly := newPublishHarness(t, seed)
			stReqOnly, err := hReqOnly.stager.Stage(t.Context(), hReqOnly.operand)
			testutil.FailErr(t, "stage req-only", err)
			defer func() { _ = stReqOnly.Close() }()
			injectIntentRow(t, stReqOnly.Path(), intentObj)
			prepReqOnly, err := shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
				Invocation: shell.Invocation{Args: []string{hReqOnly.operand}, Broker: hReqOnly.broker, Budget: hReqOnly.budget, OperationID: "req-only-" + intentObj.Name},
				Stage:      stReqOnly,
			})
			testutil.FailErr(t, "preflight req-only", err)
			if !prepReqOnly.Empty {
				t.Fatalf("request-only staged DB for %s entered review: objects=%v", intentObj.Name, prepReqOnly.Summary.AllObjects())
			}

			// Mixed staged DB vs plain ordinary-table edit: digest and objects must be identical.
			proposeMixed := func(withReq bool) *shell.PreparedStagedPublish {
				h := newPublishHarness(t, seed)
				st, err := h.stager.Stage(t.Context(), h.operand)
				testutil.FailErr(t, "stage", err)
				defer func() { _ = st.Close() }()
				execStagedSQL(t, h, st, "INSERT INTO items VALUES(1, 'plain')")
				if withReq {
					injectIntentRow(t, st.Path(), intentObj)
				}
				prep, err := shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
					Invocation: shell.Invocation{
						Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "mixed-" + intentObj.Name,
						AdmitWrite: func(context.Context, shell.Write) error { return nil },
					},
					Stage: st,
				})
				testutil.FailErr(t, "preflight mixed", err)
				return prep
			}
			plain := proposeMixed(false)
			mixed := proposeMixed(true)
			if plain.Empty || mixed.Empty {
				t.Fatalf("ordinary table items unexpectedly treated as empty: plain=%v mixed=%v", plain.Empty, mixed.Empty)
			}
			if plain.Summary.Digest != mixed.Summary.Digest {
				t.Fatalf("intent row in %s altered changeset digest: plain=%q mixed=%q", intentObj.Name, plain.Summary.Digest, mixed.Summary.Digest)
			}
			if len(mixed.Summary.AllObjects()) != 1 || mixed.Summary.AllObjects()[0] != "items" {
				t.Fatalf("mixed objects for %s = %v, want [items]", intentObj.Name, mixed.Summary.AllObjects())
			}

			// A trigger on an ordinary table writing the declared intent table must be refused.
			h := newPublishHarness(t, seed)
			stage, err := h.stager.Stage(t.Context(), h.operand)
			testutil.FailErr(t, "stage", err)
			defer func() { _ = stage.Close() }()
			sb := stageOnlyBroker{Broker: h.broker, operand: h.operand, stage: stage}
			r, err := shell.OpenStaged(t.Context(), shell.Invocation{
				Args: []string{h.operand}, Broker: sb, Budget: h.budget,
			})
			testutil.FailErr(t, "open staged", err)
			defer func() { _ = r.Close() }()
			vals := make([]string, len(intentObj.Columns))
			for i := range vals {
				vals[i] = "'v'"
			}
			trigSQL := fmt.Sprintf("CREATE TRIGGER bad_req AFTER INSERT ON items BEGIN INSERT INTO %s VALUES(%s); END", intentObj.Name, strings.Join(vals, ","))
			_, err = r.Execute(trigSQL, shell.Parameters{})
			if err == nil {
				_, err = r.Execute("INSERT INTO items VALUES(1, 'trigger_fire')", shell.Parameters{})
			}
			if err == nil {
				t.Fatalf("trigger writing %s was unexpectedly allowed", intentObj.Name)
			}
		})
	}
}

func injectIntentRow(t *testing.T, dbPath string, obj schema.Object) {
	t.Helper()
	injectIntentRowAs(t, dbPath, obj, obj.Name)
}

func injectIntentRowAs(t *testing.T, dbPath string, obj schema.Object, tableName string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open staged db", err)
	defer func() { _ = db.Close() }()
	createSQL := strings.Replace(obj.SQL, "CREATE TABLE "+obj.Name, "CREATE TABLE IF NOT EXISTS "+tableName, 1)
	_, err = db.Exec(createSQL)
	testutil.FailErr(t, "ensure intent table "+tableName, err)
	vals := make([]string, len(obj.Columns))
	for i := range vals {
		vals[i] = fmt.Sprintf("'v%d'", i)
	}
	_, err = db.Exec(fmt.Sprintf("INSERT INTO %s VALUES(%s)", tableName, strings.Join(vals, ",")))
	testutil.FailErr(t, "inject intent row "+tableName, err)
}

// TestStagedReviewIntentIdentityAndQuotedLookalikes verifies SQLite identifier
// identity across schema classification, staging, review, and publication:
// ASCII case variants of registered intent tables stay excluded, while distinct
// quoted whitespace lookalikes (such as " rename_requests ") remain ordinary
// tables whose effects and committed rows survive both in isolation and mixed
// with genuine intent rows.
func TestStagedReviewIntentIdentityAndQuotedLookalikes(t *testing.T) {
	objects, err := schema.Objects()
	testutil.FailErr(t, "schema objects", err)
	var intents []schema.Object
	for _, obj := range objects {
		if obj.Kind == schema.Intent {
			intents = append(intents, obj)
		}
	}
	if len(intents) == 0 {
		t.Fatal("expected at least one declared intent table in howl/schema")
	}

	const seed = "CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT)"
	for _, intentObj := range intents {
		t.Run(intentObj.Name, func(t *testing.T) {
			// 1. ASCII case variant of the declared intent relation stays excluded.
			hUpper := newPublishHarness(t, seed)
			stUpper, err := hUpper.stager.Stage(t.Context(), hUpper.operand)
			testutil.FailErr(t, "stage uppercase intent", err)
			defer func() { _ = stUpper.Close() }()
			injectIntentRowAs(t, stUpper.Path(), intentObj, strings.ToUpper(intentObj.Name))
			prepUpper, err := shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
				Invocation: shell.Invocation{Args: []string{hUpper.operand}, Broker: hUpper.broker, Budget: hUpper.budget, OperationID: "upper-" + intentObj.Name},
				Stage:      stUpper,
			})
			testutil.FailErr(t, "preflight uppercase intent", err)
			if !prepUpper.Empty {
				t.Fatalf("uppercase intent %s entered review: objects=%v", strings.ToUpper(intentObj.Name), prepUpper.Summary.AllObjects())
			}

			// 2. Quoted whitespace lookalike in isolation vs mixed with genuine request.
			lookalike := " " + intentObj.Name + " "
			quoted := `"` + lookalike + `"`
			runLookalike := func(withGenuine bool) (string, string) {
				h := newPublishHarness(t, seed)
				st, err := h.stager.Stage(t.Context(), h.operand)
				testutil.FailErr(t, "stage lookalike", err)
				defer func() { _ = st.Close() }()
				execStagedSQL(t, h, st, fmt.Sprintf("CREATE TABLE %s(id INTEGER PRIMARY KEY, body TEXT)", quoted))
				execStagedSQL(t, h, st, fmt.Sprintf("INSERT INTO %s VALUES(1, 'ordinary-%s')", quoted, intentObj.Name))
				if withGenuine {
					injectIntentRow(t, st.Path(), intentObj)
				}
				req := shell.PublishStagedRequest{
					Invocation: shell.Invocation{
						Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "lookalike-" + intentObj.Name,
						AdmitWrite: func(context.Context, shell.Write) error { return nil },
					},
					Stage: st,
				}
				prep, err := shell.PreflightStaged(t.Context(), req)
				testutil.FailErr(t, "preflight lookalike", err)
				if prep.Empty {
					t.Fatalf("quoted lookalike %q was wrongly excluded as intent (withGenuine=%v)", lookalike, withGenuine)
				}
				objs := prep.Summary.AllObjects()
				if len(objs) != 1 || objs[0] != lookalike {
					t.Fatalf("lookalike objects (withGenuine=%v) = %q, want [%q]", withGenuine, objs, lookalike)
				}
				if prep.Summary.ResultingRows[lookalike] != 1 {
					t.Fatalf("lookalike resulting rows = %d, want 1", prep.Summary.ResultingRows[lookalike])
				}
				_, _, err = shell.CommitStaged(t.Context(), req, prep)
				testutil.FailErr(t, "commit lookalike", err)

				// Verify committed DB holds the ordinary lookalike row and no staged intent rows.
				db, err := sql.Open("sqlite", h.committed)
				testutil.FailErr(t, "open committed db", err)
				defer func() { _ = db.Close() }()
				var body string
				testutil.FailErr(t, "query committed lookalike", db.QueryRow("SELECT body FROM "+quoted+" WHERE id=1").Scan(&body))
				if body != "ordinary-"+intentObj.Name {
					t.Fatalf("committed lookalike body = %q, want %q", body, "ordinary-"+intentObj.Name)
				}
				var intentCount int
				if err := db.QueryRow("SELECT count(*) FROM " + intentObj.Name).Scan(&intentCount); err == nil && intentCount != 0 {
					t.Fatalf("committed genuine intent table %s has %d rows after staged commit, want 0", intentObj.Name, intentCount)
				}
				return prep.Summary.Digest, h.committed
			}

			isolatedDigest, _ := runLookalike(false)
			mixedDigest, _ := runLookalike(true)
			if isolatedDigest != mixedDigest {
				t.Fatalf("genuine intent row altered lookalike digest: isolated=%q mixed=%q", isolatedDigest, mixedDigest)
			}
		})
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
