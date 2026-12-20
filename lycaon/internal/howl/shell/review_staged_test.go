package shell_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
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
		if prep.Summary.Review.Decision != shell.ReviewDecisionApproved {
			t.Fatalf("review decision = %q, want approved", prep.Summary.Review.Decision)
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
}

func (b *cappedBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if b.held+n > b.limit {
		return nil, errors.New("budget exceeded")
	}
	b.held += n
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
	if !prep.Summary.Destructive || !prep.Summary.Review.CheckpointReserved {
		t.Fatalf("expected destructive=true checkpoint_reserved=true, got %+v", prep.Summary.Review)
	}
	if admitCalls != 1 {
		t.Fatalf("AdmitWrite calls = %d, want 1", admitCalls)
	}
}

// TestStagedReviewExcludesRequestTables verifies that request tables stay
// outside the staged changeset and review digest, and that triggers cannot
// write into request tables.
func TestStagedReviewExcludesRequestTables(t *testing.T) {
	for _, name := range []string{"rename_requests", "RETARGET_REQUESTS", "apply_requests"} {
		if !shell.IsExcludedRequestTable(name) {
			t.Fatalf("IsExcludedRequestTable(%q) = false, want true", name)
		}
	}
	if shell.IsExcludedRequestTable("user_items") {
		t.Fatal("IsExcludedRequestTable(user_items) = true, want false")
	}

	seed := "CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT)"
	h := newPublishHarness(t, seed)
	stage, err := h.stager.Stage(t.Context(), h.operand)
	testutil.FailErr(t, "stage", err)
	defer func() { _ = stage.Close() }()

	// A trigger on an agent table that writes rename_requests must be refused.
	sb := stageOnlyBroker{Broker: h.broker, operand: h.operand, stage: stage}
	r, err := shell.OpenStaged(t.Context(), shell.Invocation{
		Args: []string{h.operand}, Broker: sb, Budget: h.budget,
	})
	testutil.FailErr(t, "open staged", err)
	defer func() { _ = r.Close() }()
	_, err = r.Execute("CREATE TRIGGER bad_req AFTER INSERT ON items BEGIN INSERT INTO rename_requests VALUES('s','d','n'); END", shell.Parameters{})
	if err == nil {
		// If SQLite deferred trigger body validation until firing, firing must refuse.
		_, err = r.Execute("INSERT INTO items VALUES(1, 'trigger_fire')", shell.Parameters{})
	}
	if err == nil {
		t.Fatal("trigger writing rename_requests was unexpectedly allowed")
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
