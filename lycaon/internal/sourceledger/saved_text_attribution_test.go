package sourceledger

import (
	"github.com/lycaon/lycaon/internal/timelayout"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A line attributed from saved text names the change that published it, as
// the ledger path does, so line facts can ask about that change.
func TestSavedTextAttributionNamesThePublishingEffect(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, sqlDB, "p1")
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind)
		VALUES ('r1', 'p1', '/tmp/source-ledger-test', 'source-ledger-test', 1, ?, 'attached')`, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "insert root", err)
	store, ctx := New(sqlDB, t.TempDir(), Timing{}), t.Context()
	location := RecordLocation{RootID: "r1", Path: "a.txt"}
	base := &TextState{DocumentID: "doc", Epoch: 1, Revision: 1, Spans: []TextSpan{{Index: 0, Length: 6, Client: 1}}}
	mustRecord(t, store, ctx, RecordInput{RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpCreate,
		Origin: api.SourceChangeOriginExternal, OperationID: "op-create", After: []byte("alpha\n"), TextAfter: base})
	created, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt")
	testutil.FailErr(t, "created", err)

	tx, err := sqlDB.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin", err)
	testutil.FailErr(t, "contribution", RecordTextContributionTx(ctx, tx, TextContribution{ProjectID: "p1", FileID: created.FileID,
		DocumentID: "doc", Epoch: 1, Revision: 2, OperationID: "op-edit", Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1,
		ToolCallID: "call-1", ToolName: "edit", Inserted: []TextIdentityRange{{Client: 2, End: 6}}, CreatedAt: time.Now().UTC()}))
	testutil.FailErr(t, "commit", tx.Commit())
	edited := &TextState{DocumentID: "doc", Epoch: 1, Revision: 2, Spans: []TextSpan{{Index: 0, Length: 6, Client: 1}, {Index: 6, Length: 6, Client: 2}}}
	mustRecord(t, store, ctx, RecordInput{RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1, ToolCallID: "call-1", OperationID: "op-edit",
		Before: []byte("alpha\n"), After: []byte("alpha\ngamma\n"), TextBefore: base, TextAfter: edited})

	res, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt")
	testutil.FailErr(t, "attribution", err)
	var effectID string
	for _, interval := range res.Intervals {
		if interval.Origin == api.SourceChangeOriginAgent && interval.StartLine == 2 {
			effectID = interval.EffectID
		}
	}
	if effectID == "" {
		t.Fatalf("the agent's line names no change: %+v", res.Intervals)
	}
	var call string
	testutil.FailErr(t, "effect", sqlDB.QueryRowContext(ctx, `SELECT o.tool_call_id FROM source_effects e JOIN source_operations o ON o.id = e.operation_id WHERE e.id = ?`, effectID).Scan(&call))
	if call != "call-1" {
		t.Fatalf("line names the change made by %q, want the edit's call", call)
	}
}

func TestSavedTextAttributionKeepsPerContributionTimeAndEffectForSameAuthor(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, sqlDB, "p1")
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind)
		VALUES ('r1', 'p1', '/tmp/source-ledger-test', 'source-ledger-test', 1, ?, 'attached')`, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "insert root", err)
	store, ctx := New(sqlDB, t.TempDir(), Timing{}), t.Context()
	location := RecordLocation{RootID: "r1", Path: "same-author.txt"}

	t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)

	base := &TextState{DocumentID: "doc-same", Epoch: 1, Revision: 1, Spans: []TextSpan{{Index: 0, Length: 5, Client: 1}}}
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpCreate,
		Origin: api.SourceChangeOriginExternal, OperationID: "op-create",
		After: []byte("base\n"), TextAfter: base,
	})
	created, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "same-author.txt")
	testutil.FailErr(t, "created attribution", err)

	tx, err := sqlDB.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin c1", err)
	testutil.FailErr(t, "record c1", RecordTextContributionTx(ctx, tx, TextContribution{
		ProjectID: "p1", FileID: created.FileID, DocumentID: "doc-same", Epoch: 1, Revision: 2,
		OperationID: "op-a1", Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1,
		ToolCallID: "call-1", ToolName: "edit",
		Inserted: []TextIdentityRange{{Client: 2, Start: 0, End: 6}}, CreatedAt: t1,
	}))
	testutil.FailErr(t, "commit c1", tx.Commit())

	mid := &TextState{
		DocumentID: "doc-same", Epoch: 1, Revision: 2,
		Spans: []TextSpan{
			{Index: 0, Length: 5, Client: 1, Clock: 0},
			{Index: 5, Length: 6, Client: 2, Clock: 0},
		},
	}
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1, ToolCallID: "call-1",
		OperationID: "op-a1",
		Before:      []byte("base\n"), After: []byte("base\nfirst\n"), TextBefore: base, TextAfter: mid,
	})

	tx2, err := sqlDB.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin c2", err)
	testutil.FailErr(t, "record c2", RecordTextContributionTx(ctx, tx2, TextContribution{
		ProjectID: "p1", FileID: created.FileID, DocumentID: "doc-same", Epoch: 1, Revision: 3,
		OperationID: "op-a2", Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1,
		ToolCallID: "call-1", ToolName: "edit",
		Inserted: []TextIdentityRange{{Client: 2, Start: 6, End: 13}}, CreatedAt: t2,
	}))
	testutil.FailErr(t, "commit c2", tx2.Commit())

	after := &TextState{
		DocumentID: "doc-same", Epoch: 1, Revision: 3,
		Spans: []TextSpan{
			{Index: 0, Length: 5, Client: 1, Clock: 0},
			{Index: 5, Length: 6, Client: 2, Clock: 0},
			{Index: 11, Length: 7, Client: 2, Clock: 6},
		},
	}
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1, ToolCallID: "call-1",
		OperationID: "op-a2",
		Before:      []byte("base\nfirst\n"), After: []byte("base\nfirst\nsecond\n"), TextBefore: mid, TextAfter: after,
	})

	res, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "same-author.txt")
	testutil.FailErr(t, "query attribution", err)
	var line2, line3 *AttributionInterval
	for i := range res.Intervals {
		iv := &res.Intervals[i]
		if iv.StartLine == 2 && iv.EndLine == 2 {
			line2 = iv
		}
		if iv.StartLine == 3 && iv.EndLine == 3 {
			line3 = iv
		}
	}
	if line2 == nil || line3 == nil {
		t.Fatalf("expected distinct intervals for line 2 and line 3, got %+v", res.Intervals)
	}
	if !line2.TS.Equal(t1) || !line3.TS.Equal(t2) {
		t.Fatalf("timestamps collided: line2=%v (want %v), line3=%v (want %v)", line2.TS, t1, line3.TS, t2)
	}
	if line2.EffectID == "" || line3.EffectID == "" || line2.EffectID == line3.EffectID {
		t.Fatalf("effect IDs collided or empty: line2=%q line3=%q", line2.EffectID, line3.EffectID)
	}
}
