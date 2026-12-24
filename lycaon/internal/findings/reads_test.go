package findings_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

const chat = "chat"

// team is a coordinator's chat with workers that share findings.
type team struct {
	database *db.Store
	findings *findings.SQLStore
	records  *workerrecords.Store
	chats    *store.Repositories
}

func newTeam(t *testing.T) *team {
	t.Helper()
	database := testdbfixture.Open(t, "team.db")
	testdbseed.InsertSession(t, database, chat, testdbseed.DefaultProjectID)
	return &team{database: database, findings: findings.NewSQLStore(database), records: workerrecords.New(database), chats: store.NewSQL(database)}
}

func (f *team) ask(t *testing.T, content string) api.Message {
	t.Helper()
	message := api.Message{ID: uuid.NewString(), Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: content, CreatedAt: time.Now().UTC()}
	testutil.FailErr(t, "append request", f.chats.Transcript.AppendMessages(t.Context(), chat, message))
	return message
}

func (f *team) coordinator() workerrecords.Actor {
	return workerrecords.Actor{SessionID: chat, Role: workerrecords.RoleCoordinator, PrincipalID: chat}
}

// worker creates a worker whose child session and name are both name.
func (f *team) worker(t *testing.T, name string) string {
	t.Helper()
	testdbseed.InsertChildSession(t, f.database, name, chat)
	created, err := f.records.CreateWorker(t.Context(), f.coordinator(), workerrecords.Op{ID: "create-" + name}, workerrecords.WorkerSpec{
		Name: name, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: name,
	})
	testutil.FailErr(t, "create worker", err)
	return created.WorkerID
}

// round gives a worker another job and returns the job's id.
func (f *team) round(t *testing.T, workerID, child string, ordinal int) string {
	t.Helper()
	job := fmt.Sprintf("%s-job-%d", child, ordinal)
	_, err := f.database.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, ?, ?, 'implementer', 'running', '', '', ?)`, job, testdbseed.DefaultProjectID, chat, child, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "insert job", err)
	_, err = f.records.AdmitRound(t.Context(), f.coordinator(), workerrecords.Op{ID: "admit-" + job}, workerID, workerrecords.RoundSpec{JobID: job, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	_, err = db.New(f.database).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(timelayout.Format(time.Now().UTC())), JobID: job})
	testutil.FailErr(t, "settle round", err)
	return job
}

func (f *team) share(t *testing.T, agent, summary string) {
	t.Helper()
	_, err := f.findings.Append(t.Context(), chat, agent, summary, "a.go", "detail of "+summary)
	testutil.FailErr(t, "share finding", err)
}

// states maps each finding's summary to what reader has seen of it.
func (f *team) states(t *testing.T, reader string) map[string]findings.ReadState {
	t.Helper()
	rows, err := f.findings.Shared(t.Context(), findings.SharedQuery{RootSession: chat, ReaderSession: reader})
	testutil.FailErr(t, "list shared findings", err)
	out := map[string]findings.ReadState{}
	var total, unread int64
	for _, row := range rows {
		out[row.Summary] = row.Read
		if row.Read != "" {
			total++
		}
		if row.Read == findings.ReadStateUnread {
			unread++
		}
	}
	counts, err := f.findings.Addressed(t.Context(), reader)
	testutil.FailErr(t, "count addressed findings", err)
	if counts != (findings.Addressed{Total: total, Unread: unread}) {
		t.Fatalf("%s: counts %+v, rows say %d addressed and %d unread", reader, counts, total, unread)
	}
	return out
}

func requireStates(t *testing.T, got, want map[string]findings.ReadState) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("states = %v, want %v", got, want)
	}
	for summary, state := range want {
		if got[summary] != state {
			t.Fatalf("%s is %q, want %q", summary, got[summary], state)
		}
	}
}

// A worker is addressed by what others share after the request it was created
// under. What it shared itself stays its own in every later round, and reading
// one finding settles that one for that worker alone.
func TestFindingsAreAddressedByRequestAndPublisher(t *testing.T) {
	f := newTeam(t)
	f.ask(t, "first request")
	publisher := f.worker(t, "publisher")
	f.share(t, f.round(t, publisher, "publisher", 1), "under the first request")
	f.ask(t, "second request")
	reader := f.worker(t, "reader")
	f.share(t, publisher, "after the second")
	f.share(t, f.round(t, reader, "reader", 1), "own, round one")
	f.round(t, reader, "reader", 2)
	f.share(t, "someone", "by no recorded worker")

	want := map[string]findings.ReadState{
		"under the first request": "", "after the second": findings.ReadStateUnread,
		"own, round one": "", "by no recorded worker": findings.ReadStateUnread,
	}
	requireStates(t, f.states(t, "reader"), want)
	for _, state := range f.states(t, chat) {
		if state != "" {
			t.Fatalf("a finding is addressed to the coordinator: %q", state)
		}
	}

	rows, err := f.findings.Shared(t.Context(), findings.SharedQuery{RootSession: chat, ReaderSession: "reader", WithBody: true})
	testutil.FailErr(t, "list shared findings", err)
	if publishers := []string{rows[0].WorkerID, rows[1].WorkerID, rows[2].WorkerID, rows[3].WorkerID}; !slices.Equal(publishers, []string{publisher, publisher, reader, ""}) {
		t.Fatalf("publishers = %v", publishers)
	}

	// The first finding is not addressed to the reader, so reading it records
	// nothing; a finding both read and screened in one request counts as read.
	testutil.FailErr(t, "record outcomes", f.findings.RecordOutcomes(t.Context(), "reader", findings.Outcomes{
		Queried: []int64{rows[0].ID, rows[1].ID}, Screened: []int64{rows[1].ID, rows[3].ID},
	}, "response"))
	want["after the second"], want["by no recorded worker"] = findings.ReadStateRead, findings.ReadStateBlocked
	requireStates(t, f.states(t, "reader"), want)
	if state := f.states(t, "publisher")["by no recorded worker"]; state != findings.ReadStateUnread {
		t.Fatalf("one worker's block settled the finding for another: %q", state)
	}
	first, err := f.findings.Shared(t.Context(), findings.SharedQuery{RootSession: chat, ReaderSession: "reader", Seq: rows[1].ID})
	testutil.FailErr(t, "read one finding", err)
	testutil.FailErr(t, "record a second read", f.findings.RecordOutcomes(t.Context(), "reader", findings.Outcomes{Queried: []int64{rows[1].ID, rows[3].ID}}, "later"))
	again, err := f.findings.Shared(t.Context(), findings.SharedQuery{RootSession: chat, ReaderSession: "reader", Seq: rows[1].ID})
	testutil.FailErr(t, "read one finding again", err)
	if len(first) != 1 || first[0].ReadAt == "" || again[0].ReadAt != first[0].ReadAt {
		t.Fatalf("the first read did not stand: %+v then %+v", first, again)
	}
	want["by no recorded worker"] = findings.ReadStateRead
	requireStates(t, f.states(t, "reader"), want)
}

// The request a worker was created under can be edited, or removed by going
// back in the chat, while the worker stays. What is addressed to it stays too.
func TestAddressedFindingsSurviveChangesToTheRequest(t *testing.T) {
	f := newTeam(t)
	f.ask(t, "first request")
	f.share(t, "earlier", "between the requests")
	second := f.ask(t, "second request")
	f.worker(t, "reader")
	created := time.Now().UTC()
	f.share(t, "peer", "after the second")
	want := map[string]findings.ReadState{"between the requests": "", "after the second": findings.ReadStateUnread}
	requireStates(t, f.states(t, "reader"), want)
	before, err := f.chats.Transcript.UserIntentBefore(t.Context(), chat, created)
	testutil.FailErr(t, "latest request", err)

	second.Content = "second request, edited"
	_, err = f.chats.Transcript.UpdateMessage(t.Context(), chat, second.ID, second)
	testutil.FailErr(t, "edit request", err)
	requireStates(t, f.states(t, "reader"), want)

	id := uuid.NewString()
	testutil.FailErr(t, "prepare rewind", f.chats.Rewind.PrepareRewind(t.Context(), store.RewindOperation{ID: id, SessionID: chat, AnchorMessageID: second.ID, InputDigest: "test"}))
	testutil.FailErr(t, "apply rewind files", f.chats.Rewind.SetRewindPhase(t.Context(), id, store.RewindFilesApplied, ""))
	removed, err := f.chats.Rewind.CommitRewind(t.Context(), id, chat, second.ID, api.RewindSessionResponse{})
	testutil.FailErr(t, "commit rewind", err)
	after, err := f.chats.Transcript.UserIntentBefore(t.Context(), chat, created)
	testutil.FailErr(t, "latest request after going back", err)
	if removed == 0 || !after.Before(before) {
		t.Fatalf("going back removed %d messages and left the latest request at %v, was %v", removed, after, before)
	}
	requireStates(t, f.states(t, "reader"), want)
}

// Every finding of a chat is listed, however many there are.
func TestSharedListsEveryFinding(t *testing.T) {
	f := newTeam(t)
	const shared = 501
	for i := range shared {
		f.share(t, "peer", fmt.Sprintf("finding %d", i))
	}
	if got := len(f.states(t, "")); got != shared {
		t.Fatalf("listed %d findings, want %d", got, shared)
	}
}
