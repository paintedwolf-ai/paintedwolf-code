package store

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type coordinatorRowTypes struct {
	Kind       api.MessageKind
	Assignment *api.WorkerAssignmentMeta
	Answer     *api.WorkerDecisionAnswerMeta
}

func coordinatorTypesOf(msg api.Message) coordinatorRowTypes {
	return coordinatorRowTypes{Kind: msg.Kind, Assignment: msg.WorkerAssignment, Answer: msg.DecisionAnswer}
}

// The rows a coordinator writes into a worker session keep their kind and typed
// object on every read path: full reload, session and worker pages, and the
// published message events.
func TestCoordinatorRowsKeepTheirTypesThroughStorage(t *testing.T) {
	repository := newSQLTestStore(t)
	ctx := t.Context()
	repository.SetEventOutbox(eventoutbox.New(repository.core.db, events.NewMemoryHub()))
	parent, err := repository.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	const jobID = "33333333-3333-4333-8333-333333333333"
	_, err = repository.core.db.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, agent_type, prompt, brief, created_at)
		VALUES (?, ?, 'implementer', 'fixture', 'fixture', ?)`, jobID, testdbseed.DefaultProjectID, time.Now().UTC().Format(time.RFC3339Nano))
	testutil.FailErr(t, "insert worker job", err)

	child, err := repository.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{
		AgentType: "implementer", Prompt: "Host guidance.\n\nGoal: tidy the parser", Assignment: "Goal: tidy the parser", WorkerJobID: jobID,
	})
	testutil.FailErr(t, "create child", err)
	appended := []api.Message{
		{ID: "instruction", Role: api.MessageRoleUser, Content: "Host guidance.\n\nAlso cover the lexer", WorkerID: jobID,
			Kind: api.MessageKindWorkerAssignment, WorkerAssignment: &api.WorkerAssignmentMeta{Text: "Also cover the lexer"}},
		{ID: "answer", Role: api.MessageRoleUser, Content: "User decision (relayed by coordinator): strict\nContinue the task with this choice.",
			Kind: api.MessageKindWorkerDecisionAnswer, DecisionAnswer: &api.WorkerDecisionAnswerMeta{
				RequestToolCallID: "call-1", ResolvedBy: api.WorkerDecisionResolverUser, Chosen: "strict"}},
	}
	testutil.FailErr(t, "append coordinator rows", repository.Transcript.AppendMessages(ctx, child.ID, appended...))

	all, err := repository.Transcript.GetMessages(ctx, child.ID)
	testutil.FailErr(t, "reload", err)
	if len(all) != 3 {
		t.Fatalf("reloaded %d rows", len(all))
	}
	want := map[string]coordinatorRowTypes{
		all[0].ID:     {Kind: api.MessageKindWorkerAssignment, Assignment: &api.WorkerAssignmentMeta{Text: "Goal: tidy the parser"}},
		"instruction": coordinatorTypesOf(appended[0]),
		"answer":      coordinatorTypesOf(appended[1]),
	}
	check := func(path string, rows []api.Message) {
		t.Helper()
		for _, row := range rows {
			if got := coordinatorTypesOf(row); !reflect.DeepEqual(got, want[row.ID]) {
				t.Fatalf("%s row %s = %+v, want %+v", path, row.ID, got, want[row.ID])
			}
			if row.Origin != api.MessageOriginUser || row.Authority != api.ContentAuthorityUser || row.TrustTier != api.ContentTrustTierTrusted {
				t.Fatalf("%s row %s provenance = %s/%s/%s", path, row.ID, row.Origin, row.Authority, row.TrustTier)
			}
		}
	}
	check("reload", all)

	var paged []api.Message
	var before *int64
	for {
		page, err := repository.Transcript.GetTranscriptPage(ctx, child.ID, api.TranscriptPageQuery{Limit: 1, Before: before})
		testutil.FailErr(t, "page", err)
		if len(page.Messages) == 0 {
			break
		}
		paged = append(paged, page.Messages...)
		ord := page.Messages[0].Ord
		before = &ord
	}
	if len(paged) != len(all) {
		t.Fatalf("paged %d of %d rows", len(paged), len(all))
	}
	check("session page", paged)
	workerPage, err := repository.Transcript.GetTranscriptPage(ctx, child.ID, api.TranscriptPageQuery{Limit: 10, WorkerID: jobID})
	testutil.FailErr(t, "worker page", err)
	if len(workerPage.Messages) != 2 {
		t.Fatalf("worker page rows = %d", len(workerPage.Messages))
	}
	check("worker page", workerPage.Messages)

	rows, err := repository.core.db.QueryContext(ctx, `SELECT data_json FROM event_outbox WHERE session_id = ? AND topic = ?`, child.ID, string(api.EventTopicMessage))
	testutil.FailErr(t, "read message events", err)
	defer func() { _ = rows.Close() }()
	var published []api.Message
	for rows.Next() {
		var raw string
		testutil.FailErr(t, "scan event", rows.Scan(&raw))
		var event api.MessageEvent
		testutil.FailErr(t, "decode event", json.Unmarshal([]byte(raw), &event))
		published = append(published, event.Message)
	}
	testutil.FailErr(t, "iterate events", rows.Err())
	if len(published) != len(all) {
		t.Fatalf("published %d of %d rows", len(published), len(all))
	}
	check("message event", published)
}
