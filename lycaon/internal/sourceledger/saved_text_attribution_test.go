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

func TestSavedTextAttributionCollapsesManyUpdatesOnOneLineToNewest(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, sqlDB, "p1")
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind)
		VALUES ('r1', 'p1', '/tmp/source-ledger-test', 'source-ledger-test', 1, ?, 'attached')`, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "insert root", err)
	store, ctx := New(sqlDB, t.TempDir(), Timing{}), t.Context()
	location := RecordLocation{RootID: "r1", Path: "many-on-one-line.txt"}

	base := &TextState{DocumentID: "doc-many", Epoch: 1, Revision: 1, Spans: []TextSpan{{Index: 0, Length: 5, Client: 1}}}
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpCreate,
		Origin: api.SourceChangeOriginExternal, OperationID: "op-create",
		After: []byte("base\n"), TextAfter: base,
	})
	created, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "many-on-one-line.txt")
	testutil.FailErr(t, "created attribution", err)

	baseTime := time.Date(2026, 6, 1, 11, 0, 0, 0, time.UTC)
	prevText := "base\n"
	prevState := base
	var newestTime time.Time
	spans := []TextSpan{{Index: 0, Length: 5, Client: 1, Clock: 0}}
	clock := uint32(0)
	offset := uint32(5)
	for i := range 6 {
		rev := int64(i + 2)
		opID := "op-edit-" + string(rune('a'+i))
		chunk := string(rune('a'+i)) + " "
		if i == 5 {
			chunk = "f\n"
		}
		ts := baseTime.Add(time.Duration(i+1) * time.Minute)
		newestTime = ts
		tx, err := sqlDB.BeginTx(ctx, nil)
		testutil.FailErr(t, "begin contribution", err)
		testutil.FailErr(t, "record contribution", RecordTextContributionTx(ctx, tx, TextContribution{
			ProjectID: "p1", FileID: created.FileID, DocumentID: "doc-many", Epoch: 1, Revision: rev,
			OperationID: opID, Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1,
			ToolCallID: "call-1", ToolName: "edit",
			Inserted: []TextIdentityRange{{Client: 2, Start: clock, End: clock + uint32(len(chunk))}}, CreatedAt: ts,
		}))
		testutil.FailErr(t, "commit contribution", tx.Commit())

		spans = append(spans, TextSpan{Index: offset, Length: uint32(len(chunk)), Client: 2, Clock: clock})
		clock += uint32(len(chunk))
		offset += uint32(len(chunk))
		nextText := prevText + chunk
		nextState := &TextState{DocumentID: "doc-many", Epoch: 1, Revision: rev, Spans: append([]TextSpan(nil), spans...)}
		mustRecord(t, store, ctx, RecordInput{
			RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpWrite,
			Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1, ToolCallID: "call-1",
			OperationID: opID, Before: []byte(prevText), After: []byte(nextText),
			TextBefore: prevState, TextAfter: nextState,
		})
		prevText = nextText
		prevState = nextState
	}

	res, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "many-on-one-line.txt")
	testutil.FailErr(t, "query attribution", err)
	var line2 []AttributionInterval
	for _, iv := range res.Intervals {
		if iv.Origin == api.SourceChangeOriginAgent && iv.StartLine <= 2 && iv.EndLine >= 2 {
			line2 = append(line2, iv)
		}
	}
	if len(line2) != 1 {
		t.Fatalf("expected 1 interval for line 2 after 6 updates by same author, got %d: %+v", len(line2), line2)
	}
	if !line2[0].TS.Equal(newestTime) {
		t.Fatalf("line 2 timestamp = %v, want newest %v", line2[0].TS, newestTime)
	}
	effects, err := store.History.QueryFileEffects(ctx, "p1", sourcebranch.Trunk, created.FileID, 0, 0, 10)
	testutil.FailErr(t, "query file effects", err)
	if len(effects.Effects) == 0 || line2[0].EffectID != effects.Effects[0].ID {
		t.Fatalf("line 2 effect ID = %q, want newest effect %q", line2[0].EffectID, effects.Effects[0].ID)
	}
}

func TestSavedTextAttributionSplitsOuterRangeWhenMiddleLineUpdatedLater(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, sqlDB, "p1")
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind)
		VALUES ('r1', 'p1', '/tmp/source-ledger-test', 'source-ledger-test', 1, ?, 'attached')`, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "insert root", err)
	store, ctx := New(sqlDB, t.TempDir(), Timing{}), t.Context()
	location := RecordLocation{RootID: "r1", Path: "split-range.txt"}

	t1 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Minute)

	base := &TextState{DocumentID: "doc-split", Epoch: 1, Revision: 1, Spans: []TextSpan{{Index: 0, Length: 5, Client: 1}}}
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpCreate,
		Origin: api.SourceChangeOriginExternal, OperationID: "op-create",
		After: []byte("head\n"), TextAfter: base,
	})
	created, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "split-range.txt")
	testutil.FailErr(t, "created attribution", err)

	// Contribution 1 adds lines 2..4 ("L2\nL3\nL4\n", 9 UTF-16 units).
	tx1, err := sqlDB.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin c1", err)
	testutil.FailErr(t, "record c1", RecordTextContributionTx(ctx, tx1, TextContribution{
		ProjectID: "p1", FileID: created.FileID, DocumentID: "doc-split", Epoch: 1, Revision: 2,
		OperationID: "op-outer", Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1,
		ToolCallID: "call-1", ToolName: "edit",
		Inserted: []TextIdentityRange{{Client: 2, Start: 0, End: 9}}, CreatedAt: t1,
	}))
	testutil.FailErr(t, "commit c1", tx1.Commit())

	mid := &TextState{
		DocumentID: "doc-split", Epoch: 1, Revision: 2,
		Spans: []TextSpan{
			{Index: 0, Length: 5, Client: 1, Clock: 0},
			{Index: 5, Length: 9, Client: 2, Clock: 0},
		},
	}
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1, ToolCallID: "call-1",
		OperationID: "op-outer", Before: []byte("head\n"), After: []byte("head\nL2\nL3\nL4\n"),
		TextBefore: base, TextAfter: mid,
	})

	// Contribution 2 by the same author appends "!" on line 3 ("L3!\n").
	tx2, err := sqlDB.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin c2", err)
	testutil.FailErr(t, "record c2", RecordTextContributionTx(ctx, tx2, TextContribution{
		ProjectID: "p1", FileID: created.FileID, DocumentID: "doc-split", Epoch: 1, Revision: 3,
		OperationID: "op-inner", Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1,
		ToolCallID: "call-1", ToolName: "edit",
		Inserted: []TextIdentityRange{{Client: 2, Start: 9, End: 10}}, CreatedAt: t2,
	}))
	testutil.FailErr(t, "commit c2", tx2.Commit())

	after := &TextState{
		DocumentID: "doc-split", Epoch: 1, Revision: 3,
		Spans: []TextSpan{
			{Index: 0, Length: 5, Client: 1, Clock: 0},
			{Index: 5, Length: 5, Client: 2, Clock: 0},  // "L2\nL3"
			{Index: 10, Length: 1, Client: 2, Clock: 9}, // "!"
			{Index: 11, Length: 4, Client: 2, Clock: 5}, // "\nL4\n"
		},
	}
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1, ToolCallID: "call-1",
		OperationID: "op-inner", Before: []byte("head\nL2\nL3\nL4\n"), After: []byte("head\nL2\nL3!\nL4\n"),
		TextBefore: mid, TextAfter: after,
	})

	res, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "split-range.txt")
	testutil.FailErr(t, "query attribution", err)
	var agentIvs []AttributionInterval
	for _, iv := range res.Intervals {
		if iv.Origin == api.SourceChangeOriginAgent {
			agentIvs = append(agentIvs, iv)
		}
	}
	if len(agentIvs) != 3 {
		t.Fatalf("expected 3 intervals (lines 2, 3, 4), got %d: %+v", len(agentIvs), agentIvs)
	}
	if agentIvs[0].StartLine != 2 || agentIvs[0].EndLine != 2 || !agentIvs[0].TS.Equal(t1) {
		t.Fatalf("line 2 interval = %+v, want line 2 at %v", agentIvs[0], t1)
	}
	if agentIvs[1].StartLine != 3 || agentIvs[1].EndLine != 3 || !agentIvs[1].TS.Equal(t2) {
		t.Fatalf("line 3 interval = %+v, want line 3 at %v", agentIvs[1], t2)
	}
	if agentIvs[2].StartLine != 4 || agentIvs[2].EndLine != 4 || !agentIvs[2].TS.Equal(t1) {
		t.Fatalf("line 4 interval = %+v, want line 4 at %v", agentIvs[2], t1)
	}
	if agentIvs[0].EffectID != agentIvs[2].EffectID || agentIvs[1].EffectID == agentIvs[0].EffectID {
		t.Fatalf("unexpected effect IDs: line2=%q line3=%q line4=%q", agentIvs[0].EffectID, agentIvs[1].EffectID, agentIvs[2].EffectID)
	}
}

func TestSavedTextAttributionKeepsTwoAuthorsOnSameLine(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, sqlDB, "p1")
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind)
		VALUES ('r1', 'p1', '/tmp/source-ledger-test', 'source-ledger-test', 1, ?, 'attached')`, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "insert root", err)
	store, ctx := New(sqlDB, t.TempDir(), Timing{}), t.Context()
	location := RecordLocation{RootID: "r1", Path: "two-authors.txt"}

	t1 := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)
	t2 := t1.Add(3 * time.Minute)

	base := &TextState{DocumentID: "doc-two", Epoch: 1, Revision: 1, Spans: []TextSpan{{Index: 0, Length: 5, Client: 1}}}
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpCreate,
		Origin: api.SourceChangeOriginExternal, OperationID: "op-create",
		After: []byte("base\n"), TextAfter: base,
	})
	created, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "two-authors.txt")
	testutil.FailErr(t, "created attribution", err)

	tx1, err := sqlDB.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin c1", err)
	testutil.FailErr(t, "record c1", RecordTextContributionTx(ctx, tx1, TextContribution{
		ProjectID: "p1", FileID: created.FileID, DocumentID: "doc-two", Epoch: 1, Revision: 2,
		OperationID: "op-s1", Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1,
		ToolCallID: "call-1", ToolName: "edit",
		Inserted: []TextIdentityRange{{Client: 2, Start: 0, End: 4}}, CreatedAt: t1,
	}))
	testutil.FailErr(t, "commit c1", tx1.Commit())

	mid := &TextState{
		DocumentID: "doc-two", Epoch: 1, Revision: 2,
		Spans: []TextSpan{
			{Index: 0, Length: 5, Client: 1, Clock: 0},
			{Index: 5, Length: 4, Client: 2, Clock: 0},
		},
	}
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1, ToolCallID: "call-1",
		OperationID: "op-s1", Before: []byte("base\n"), After: []byte("base\none "),
		TextBefore: base, TextAfter: mid,
	})

	tx2, err := sqlDB.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin c2", err)
	testutil.FailErr(t, "record c2", RecordTextContributionTx(ctx, tx2, TextContribution{
		ProjectID: "p1", FileID: created.FileID, DocumentID: "doc-two", Epoch: 1, Revision: 3,
		OperationID: "op-s2", Origin: api.SourceChangeOriginAgent, SessionID: "s2", Turn: 1,
		ToolCallID: "call-2", ToolName: "edit",
		Inserted: []TextIdentityRange{{Client: 3, Start: 0, End: 4}}, CreatedAt: t2,
	}))
	testutil.FailErr(t, "commit c2", tx2.Commit())

	after := &TextState{
		DocumentID: "doc-two", Epoch: 1, Revision: 3,
		Spans: []TextSpan{
			{Index: 0, Length: 5, Client: 1, Clock: 0},
			{Index: 5, Length: 4, Client: 2, Clock: 0},
			{Index: 9, Length: 4, Client: 3, Clock: 0},
		},
	}
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginAgent, SessionID: "s2", Turn: 1, ToolCallID: "call-2",
		OperationID: "op-s2", Before: []byte("base\none "), After: []byte("base\none two\n"),
		TextBefore: mid, TextAfter: after,
	})

	res, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "two-authors.txt")
	testutil.FailErr(t, "query attribution", err)
	sessions := map[string]AttributionInterval{}
	for _, iv := range res.Intervals {
		if iv.Origin == api.SourceChangeOriginAgent && iv.StartLine == 2 && iv.EndLine == 2 {
			sessions[iv.SessionID] = iv
		}
	}
	if len(sessions) != 2 || sessions["s1"].EffectID == "" || sessions["s2"].EffectID == "" {
		t.Fatalf("expected both authors s1 and s2 on line 2, got %+v", res.Intervals)
	}
}

func TestSavedTextAttributionKeepsMixedActorClassesRegardlessOfOrder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		userFirst bool
	}{
		{name: "user_then_agent", userFirst: true},
		{name: "agent_then_user", userFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB := testdbfixture.Open(t, "store.db")
			testdbseed.InsertProject(t, sqlDB, "p1")
			_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind)
				VALUES ('r1', 'p1', '/tmp/source-ledger-test', 'source-ledger-test', 1, ?, 'attached')`, timelayout.Format(time.Now().UTC()))
			testutil.FailErr(t, "insert root", err)
			store, ctx := New(sqlDB, t.TempDir(), Timing{}), t.Context()
			var ownerID string
			testutil.FailErr(t, "owner person", sqlDB.QueryRowContext(ctx, `SELECT id FROM people LIMIT 1`).Scan(&ownerID))
			location := RecordLocation{RootID: "r1", Path: "mixed-order.txt"}

			t1 := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
			t2 := t1.Add(2 * time.Minute)

			base := &TextState{DocumentID: "doc-mixed", Epoch: 1, Revision: 1, Spans: []TextSpan{{Index: 0, Length: 5, Client: 1}}}
			mustRecord(t, store, ctx, RecordInput{
				RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpCreate,
				Origin: api.SourceChangeOriginExternal, OperationID: "op-create",
				After: []byte("base\n"), TextAfter: base,
			})
			created, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "mixed-order.txt")
			testutil.FailErr(t, "created attribution", err)

			tx1, err := sqlDB.BeginTx(ctx, nil)
			testutil.FailErr(t, "begin c1", err)
			testutil.FailErr(t, "record c1", RecordTextContributionTx(ctx, tx1, TextContribution{
				ProjectID: "p1", FileID: created.FileID, DocumentID: "doc-mixed", Epoch: 1, Revision: 2,
				OperationID: "op-user", Origin: api.SourceChangeOriginUser, PersonID: ownerID,
				Inserted: []TextIdentityRange{{Client: 2, Start: 0, End: 5}}, CreatedAt: t1,
			}))
			testutil.FailErr(t, "commit c1", tx1.Commit())

			mid := &TextState{
				DocumentID: "doc-mixed", Epoch: 1, Revision: 2,
				Spans: []TextSpan{
					{Index: 0, Length: 5, Client: 1, Clock: 0},
					{Index: 5, Length: 5, Client: 2, Clock: 0},
				},
			}
			mustRecord(t, store, ctx, RecordInput{
				RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpWrite,
				Origin: api.SourceChangeOriginUser, PersonID: ownerID,
				OperationID: "op-user", Before: []byte("base\n"), After: []byte("base\nuser "),
				TextBefore: base, TextAfter: mid,
			})

			tx2, err := sqlDB.BeginTx(ctx, nil)
			testutil.FailErr(t, "begin c2", err)
			testutil.FailErr(t, "record c2", RecordTextContributionTx(ctx, tx2, TextContribution{
				ProjectID: "p1", FileID: created.FileID, DocumentID: "doc-mixed", Epoch: 1, Revision: 3,
				OperationID: "op-agent", Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1,
				ToolCallID: "call-1", ToolName: "edit",
				Inserted: []TextIdentityRange{{Client: 3, Start: 0, End: 6}}, CreatedAt: t2,
			}))
			testutil.FailErr(t, "commit c2", tx2.Commit())

			var afterSpans []TextSpan
			var afterContent string
			if tc.userFirst {
				afterSpans = []TextSpan{
					{Index: 0, Length: 5, Client: 1, Clock: 0},
					{Index: 5, Length: 5, Client: 2, Clock: 0},
					{Index: 10, Length: 6, Client: 3, Clock: 0},
				}
				afterContent = "base\nuser agent\n"
			} else {
				afterSpans = []TextSpan{
					{Index: 0, Length: 5, Client: 1, Clock: 0},
					{Index: 5, Length: 6, Client: 3, Clock: 0},
					{Index: 11, Length: 5, Client: 2, Clock: 0},
				}
				afterContent = "base\nagent user\n"
			}
			after := &TextState{DocumentID: "doc-mixed", Epoch: 1, Revision: 3, Spans: afterSpans}
			mustRecord(t, store, ctx, RecordInput{
				RecordLocation: location, ProjectID: "p1", Op: api.SourceChangeOpWrite,
				Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1, ToolCallID: "call-1",
				OperationID: "op-agent", Before: []byte("base\nuser "), After: []byte(afterContent),
				TextBefore: mid, TextAfter: after,
			})

			res, err := store.History.QueryAttribution(ctx, "p1", sourcebranch.Trunk, "r1", "mixed-order.txt")
			testutil.FailErr(t, "query attribution", err)
			byOrigin := map[api.SourceChangeOrigin]AttributionInterval{}
			for _, iv := range res.Intervals {
				if iv.StartLine == 2 && iv.EndLine == 2 {
					byOrigin[iv.Origin] = iv
				}
			}
			if len(byOrigin) != 2 {
				t.Fatalf("line 2 intervals = %+v, want both user and agent", res.Intervals)
			}
			userIv, okU := byOrigin[api.SourceChangeOriginUser]
			agentIv, okA := byOrigin[api.SourceChangeOriginAgent]
			if !okU || !okA {
				t.Fatalf("missing expected origins on line 2: %+v", res.Intervals)
			}
			if !userIv.TS.Equal(t1) || userIv.EffectID == "" {
				t.Fatalf("user interval lost change metadata: %+v", userIv)
			}
			if !agentIv.TS.Equal(t2) || agentIv.EffectID == "" || agentIv.EffectID == userIv.EffectID {
				t.Fatalf("agent interval lost or collided change metadata: agent=%+v user=%+v", agentIv, userIv)
			}
			if ClassifyActor(userIv.Origin, userIv.SessionID, "viewer") != ActorUser ||
				ClassifyActor(agentIv.Origin, agentIv.SessionID, "viewer") != ActorAgent {
				t.Fatalf("unexpected actor classes for line 2 intervals: user=%+v agent=%+v", userIv, agentIv)
			}
		})
	}
}
