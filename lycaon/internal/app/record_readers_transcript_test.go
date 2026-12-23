package app

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/app/interactions"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// The host's own example for observation_lines and the join from a result to
// its lines both run as SQL over the bound readers.
func TestTranscriptRelationsAnswerThroughSQL(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	sqlDB := testdbfixture.Open(t, "transcript.db")
	testdbseed.InsertSession(t, sqlDB, "sess-coord", testdbseed.DefaultProjectID)
	st := store.NewSQL(sqlDB)
	st.SetDataDir(dir)

	handle, content, err := st.Evidence.CommitEvidenceToolResult(ctx, "sess-coord", dir, "command", map[string]any{"command": "true"}, "first\nsecond")
	testutil.FailErr(t, "record result", err)
	testutil.FailErr(t, "append result", st.Transcript.AppendMessages(ctx, "sess-coord", api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Content: content, EvidenceHandles: []string{handle},
		ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "call-1", Content: content, Outcome: api.ToolResultOutcomeCompleted},
	}))

	runs := processruns.New(sqlDB, "boot-1", func(_ context.Context, start processruns.Start) string { return start.Command })
	calls := heldcall.New(nil, nil, runs)
	t.Cleanup(func() { testutil.FailErr(t, "close held calls", calls.Close(context.WithoutCancel(ctx))) })
	release := make(chan struct{})
	defer close(release)
	outcome, err := calls.Run(ctx, heldcall.Spec{
		SessionID: "sess-coord", ProjectID: testdbseed.DefaultProjectID, Tool: "grep", ArgsDigest: "digest", Budget: time.Millisecond,
	}, func(context.Context) heldcall.Settled {
		<-release
		return heldcall.Settled{Tool: "grep", Outcome: api.ToolResultOutcomeCompleted}
	})
	testutil.FailErr(t, "hold call", err)

	b := &serveBuilder{
		boards:       &boards.Runtime{Recall: recall.NewService(sqlDB, dir)},
		interactions: interactions.Runtime{Calls: calls},
	}
	readers := &recordrelations.Readers{}
	b.recordReaders().bindTranscript(ctx, tools.ToolContext{Identity: tools.InvocationIdentity{
		SessionID: "sess-coord", RootSessionID: "sess-coord", ProjectID: testdbseed.DefaultProjectID,
	}}, readers)
	reader, err := shell.OpenReader(ctx, shell.Invocation{
		Args: []string{"records.db"}, Broker: &appRecordsTestBroker{readers: readers}, Budget: appRecordsTestBudget{},
	})
	testutil.FailErr(t, "open reader", err)
	t.Cleanup(func() { _ = reader.Close() })
	first := func(query string) []any {
		t.Helper()
		cursor, err := reader.Execute(query, shell.Parameters{})
		testutil.FailErr(t, "run "+query, err)
		defer func() { _ = cursor.Close() }()
		row, err := cursor.Next()
		testutil.FailErr(t, "read "+query, err)
		return row
	}

	lines, ok := recordrelations.Lookup(string(recordrelations.ObservationLines))
	if !ok {
		t.Fatal("observation_lines is not in the catalog")
	}
	if row := first(lines.Example()); len(row) != len(lines.Columns) || row[0] != handle || row[3] != "first" {
		t.Errorf("host example returned %v", row)
	}
	joined := `SELECT count(*) FROM observations o JOIN observation_lines l
		ON l.handle_id = o.handle_id AND l.session_id = o.session_id WHERE o.tool = 'command'`
	if row := first(joined); row[0] != int64(2) {
		t.Errorf("joined lines = %v, want 2", row)
	}
	for query, want := range map[string]string{
		"line_no BETWEEN 2 AND 9": "second",
		"instr(text, 'eco') > 0":  "second",
		"line_no = 1":             "first",
	} {
		if row := first(`SELECT text FROM observation_lines WHERE handle_id = '` + handle + `' AND session_id = 'sess-coord' AND ` + query); row[0] != want {
			t.Errorf("lines where %s = %v, want %q", query, row, want)
		}
	}
	state := `SELECT state, stopped FROM held_calls WHERE held_id = '` + outcome.Handle + `'`
	if row := first(state); row[0] != "running" || row[1] != int64(0) {
		t.Errorf("running call = %v", row)
	}
	_, err = calls.Stop("sess-coord", outcome.Handle, processruns.ReasonStoppedByAgent)
	testutil.FailErr(t, "stop call", err)
	if row := first(state); row[0] != "running" || row[1] != int64(1) {
		t.Errorf("stopping call = %v", row)
	}
}
