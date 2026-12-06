package store

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// briefWithRows mints one record per row from the ordinal the store gave it.
func briefWithRows(t *testing.T, briefJSON string, rows int) evidence.SourceChangeMint {
	t.Helper()
	return func(first int) (string, []evidence.Record, error) {
		records := make([]evidence.Record, 0, rows)
		for i := range rows {
			records = append(records, evidence.NewSourceChangeRecord(first+i))
		}
		return briefJSON, records, nil
	}
}

// A turn's brief is written once, when the turn opens; a later write for the
// same turn keeps the first, and a message that opened no turn takes none.
func TestTurnSourceBriefIsFixedWhenTheTurnOpens(t *testing.T) {

	ctx := t.Context()
	st := newSQLTestStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	first := appendUserPrompt(t, st, sess.ID, "first")
	second := appendUserPrompt(t, st, sess.ID, "second")

	none, err := st.Turns.TurnSourceBriefs(ctx, sess.ID)
	testutil.FailErr(t, "list before any brief", err)
	if len(none) != 0 {
		t.Fatalf("briefs before any write = %v", none)
	}
	testutil.FailErr(t, "put second brief", st.Turns.PutTurnSourceBrief(ctx, sess.ID, second, briefWithRows(t, `{"other_files":2}`, 0)))
	testutil.FailErr(t, "rewrite second brief", st.Turns.PutTurnSourceBrief(ctx, sess.ID, second, briefWithRows(t, `{"other_files":9}`, 0)))
	testutil.FailErr(t, "put brief for no turn", st.Turns.PutTurnSourceBrief(ctx, sess.ID, "not-a-turn", briefWithRows(t, `{"other_files":1}`, 0)))
	testutil.FailErr(t, "put empty brief", st.Turns.PutTurnSourceBrief(ctx, sess.ID, first, briefWithRows(t, " ", 0)))

	got, err := st.Turns.TurnSourceBriefs(ctx, sess.ID)
	testutil.FailErr(t, "list briefs", err)
	if len(got) != 1 || got[second] != `{"other_files":2}` {
		t.Fatalf("briefs = %v, want only the second turn's first write", got)
	}

}

// AC-Q-01: rows are citable from the moment the brief exists, each handle is
// minted once, and a row never counts as having observed the file.
func TestTurnSourceBriefMintsCitableRecords(t *testing.T) {

	ctx := t.Context()
	st := newSQLTestStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	first := appendUserPrompt(t, st, sess.ID, "first")
	second := appendUserPrompt(t, st, sess.ID, "second")

	testutil.FailErr(t, "put first brief", st.Turns.PutTurnSourceBrief(ctx, sess.ID, first, briefWithRows(t, `{"other_files":1}`, 2)))
	testutil.FailErr(t, "rewrite first brief", st.Turns.PutTurnSourceBrief(ctx, sess.ID, first, briefWithRows(t, `{"other_files":2}`, 5)))
	testutil.FailErr(t, "put brief for no turn", st.Turns.PutTurnSourceBrief(ctx, sess.ID, "not-a-turn", briefWithRows(t, `{"other_files":3}`, 5)))
	testutil.FailErr(t, "put second brief", st.Turns.PutTurnSourceBrief(ctx, sess.ID, second, briefWithRows(t, `{"other_files":4}`, 1)))

	ledger, err := st.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "load ledger", err)
	if len(ledger.Handles) != 3 {
		t.Fatalf("handles = %v, want one per recorded row", evidence.HandlesSorted(ledger))
	}
	for _, handle := range []string{"source_change#1", "source_change#2", "source_change#3"} {
		rec, ok := evidence.ResolveHandle(ledger, handle)
		if !ok {
			t.Fatalf("%s missing from %v", handle, evidence.HandlesSorted(ledger))
		}
		if rec.Kind != evidence.KindSourceChange || rec.Shape != evidence.ShapeStructuredEvent || rec.Fidelity != evidence.FidelityStructured {
			t.Fatalf("%s = %+v", handle, rec)
		}
		if rec.Path != "" || len(rec.LineRanges) != 0 || rec.Survey || len(rec.Body) != 0 {
			t.Fatalf("%s must observe no file: %+v", handle, rec)
		}
	}
	if len(ledger.ByPath) != 0 {
		t.Fatalf("rows entered the path index: %v", ledger.ByPath)
	}

}

// A brief that cannot mint is not recorded: no row may name a handle with no record.
func TestTurnSourceBriefMintFailureRecordsNothing(t *testing.T) {

	ctx := t.Context()
	st := newSQLTestStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	opening := appendUserPrompt(t, st, sess.ID, "first")
	mintErr := errors.New("mint failed")
	err = st.Turns.PutTurnSourceBrief(ctx, sess.ID, opening, func(int) (string, []evidence.Record, error) {
		return "", nil, mintErr
	})
	if !errors.Is(err, mintErr) {
		t.Fatalf("err = %v, want %v", err, mintErr)
	}
	briefs, err := st.Turns.TurnSourceBriefs(ctx, sess.ID)
	testutil.FailErr(t, "list briefs", err)
	ledger, err := st.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "load ledger", err)
	if len(briefs) != 0 || len(ledger.Handles) != 0 {
		t.Fatalf("briefs = %v handles = %v, want neither", briefs, evidence.HandlesSorted(ledger))
	}

}

func TestMintWatchMatchReceiptTx(t *testing.T) {
	ctx := t.Context()
	st := newSQLTestStore(t)
	st.SetDataDir(t.TempDir())
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	// Happy path: mint watch_match#1 (explicit project) and watch_match#2 (resolved project) in one tx.
	tx, err := st.DB().BeginTx(ctx, nil)
	testutil.FailErr(t, "begin tx", err)
	defer func() { _ = tx.Rollback() }()

	delivered1 := `watch-1 [process_done/failed]: {"exit_code":130}`
	delivered2 := `watch-2 [file_change/changed]: {"path":"main.go"}`
	h1, err := st.Evidence.MintWatchMatchReceiptTx(ctx, tx, sess.ID, sess.ProjectID, delivered1)
	testutil.FailErr(t, "mint watch_match#1", err)
	h2, err := st.Evidence.MintWatchMatchReceiptTx(ctx, tx, sess.ID, "", delivered2)
	testutil.FailErr(t, "mint watch_match#2", err)
	if h1 != "watch_match#1" || h2 != "watch_match#2" {
		t.Fatalf("minted handles = (%q, %q), want (watch_match#1, watch_match#2)", h1, h2)
	}
	testutil.FailErr(t, "commit tx", tx.Commit())

	ledger, err := st.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "load ledger", err)
	for handle, want := range map[string]string{h1: delivered1, h2: delivered2} {
		rec, ok := evidence.ResolveHandle(ledger, handle)
		if !ok {
			t.Fatalf("%s missing from ledger %v", handle, evidence.HandlesSorted(ledger))
		}
		if rec.Kind != evidence.KindWatchMatch || rec.Shape != evidence.ShapeStructuredEvent || rec.Fidelity != evidence.FidelityStructured || rec.Path != "" {
			t.Fatalf("%s metadata mismatch: %+v", handle, rec)
		}
		if !reflect.DeepEqual(rec.Body, []string{want}) {
			t.Fatalf("%s body = %v, want [%s]", handle, rec.Body, want)
		}
	}

	// Validation and error branches.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.Evidence.MintWatchMatchReceiptTx(canceled, nil, sess.ID, sess.ProjectID, delivered1); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}
	if _, err := st.Evidence.MintWatchMatchReceiptTx(ctx, nil, sess.ID, sess.ProjectID, delivered1); err == nil {
		t.Fatal("expected error for nil tx")
	}

	errTx, err := st.DB().BeginTx(ctx, nil)
	testutil.FailErr(t, "begin err tx", err)
	defer func() { _ = errTx.Rollback() }()
	if _, err := st.Evidence.MintWatchMatchReceiptTx(ctx, errTx, "  ", sess.ProjectID, delivered1); err == nil {
		t.Fatal("expected error for empty sessionID")
	}
	if _, err := st.Evidence.MintWatchMatchReceiptTx(ctx, errTx, "missing-session", "", delivered1); err == nil {
		t.Fatal("expected error resolving project for unknown session")
	}
}
