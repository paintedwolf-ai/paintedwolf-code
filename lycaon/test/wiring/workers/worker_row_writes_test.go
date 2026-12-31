package workers

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// rowRecorder is a record service that keeps what each session wrote.
type rowRecorder struct {
	mu      sync.Mutex
	written map[string][]string
}

func (*rowRecorder) Validate(context.Context, *sql.Tx, recordcommits.Commit, recordcommits.Owed, []recordrelations.WriteRequest) error {
	return nil
}

func (r *rowRecorder) Apply(_ context.Context, _ *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rows := make([]recordcommits.RowResult, len(requests))
	for i, request := range requests {
		id, _ := request.ID.(string)
		summary, _ := request.Values["summary"].(string)
		rows[i] = recordcommits.RowResult{Relation: request.Relation, RowID: id, Changed: true}
		r.written[c.SessionID] = append(r.written[c.SessionID], summary)
	}
	return rows, nil
}

// A worker started the ordinary way has no leg and may have a read scope. It
// writes its own rows either way, the coordinator does not write a worker's,
// and each reader is told what its statement does.
func TestEveryWorkerWritesItsOwnRows(t *testing.T) {
	f := newWorkerFlow(t, "own-rows")
	f.seed("main.go", "package main\n")
	profiles := map[string]string{"path-explorer": "explore_readonly", "implementer": "implement"}

	canWrite := func(session, profile string, name recordrelations.Name, columns ...string) bool {
		t.Helper()
		sess, err := f.h.Store.Sessions.Get(f.ctx, session)
		testutil.FailErr(t, "load session", err)
		host, err := f.h.Sessions.Manager.ReaderFacts.HostFacts(f.ctx, sess, profile)
		testutil.FailErr(t, "host facts", err)
		// The question is what the worker was told while it ran. An ended worker opens no database.
		host.RecordsUnreadable = false
		reader, err := prompts.NewReader(host, prompts.TurnProjection{ProfileID: profile, Declared: true, Offered: []string{"command"}})
		testutil.FailErr(t, "reader", err)
		return reader.CanWriteRecordRelation(name, recordrelations.WriteFormInsert, columns...)
	}
	childOf := func(name string) string {
		t.Helper()
		task, found, err := f.h.Workers.Tasks.ReadTask(f.ctx, f.worker(name).Rounds[0].JobID)
		testutil.FailErr(t, "load job of "+name, err)
		if !found {
			t.Fatalf("%s has no job", name)
		}
		return task.ChildSessionID
	}
	insert := func(summary string) string {
		return `sqlite3 "$db/records.db" "INSERT INTO shared_findings(summary) VALUES ('` + summary + `')"`
	}

	// Until a service applies findings, no reader is told to write one.
	for agent, profile := range profiles {
		f.scripts.Push(agent, delivers("complete", "Looked"))
		f.start("before-"+agent, agent, "Look at main")
		f.drain()
		if canWrite(childOf("before-"+agent), profile, recordrelations.SharedFindings, "summary") {
			t.Errorf("%s is told to write findings that nothing applies", agent)
		}
	}

	service, err := recordrelations.WriteService(recordrelations.SharedFindings)
	testutil.FailErr(t, "service of findings", err)
	recorder := &rowRecorder{written: map[string][]string{}}
	testutil.FailErr(t, "bind findings", f.h.Sessions.Records.Bind(service, recorder))

	want := map[string][]string{}
	for agent, profile := range profiles {
		f.scripts.Push(agent, commandCall(uuid.NewString(), insert(agent)), delivers("complete", "Wrote a finding"))
		f.start(agent, agent, "Record what main does")
		f.drain()
		session := childOf(agent)
		want[session] = []string{agent}
		if !canWrite(session, profile, recordrelations.SharedFindings, "summary") {
			t.Errorf("%s is not told that it can write findings", agent)
		}
		if canWrite(session, profile, recordrelations.Workers, "name", "agent_type", "brief") {
			t.Errorf("%s is told that it can start workers", agent)
		}
	}

	if canWrite(f.sess.ID, prompts.CoordinatorProfileID, recordrelations.SharedFindings, "summary") {
		t.Error("the coordinator is told that it can write a worker's findings")
	}
	if !canWrite(f.sess.ID, prompts.CoordinatorProfileID, recordrelations.Workers, "name", "agent_type", "brief") {
		t.Error("the coordinator is not told that it can start workers")
	}
	if out := coordinatorReads(t, f.h, f.scripts, f.sess.ID, insert("coordinator")); out.Status == 0 {
		t.Errorf("the coordinator wrote a worker's finding: %+v", out)
	}
	if !maps.EqualFunc(recorder.written, want, slices.Equal) {
		t.Errorf("rows written = %v, want %v", recorder.written, want)
	}
}
