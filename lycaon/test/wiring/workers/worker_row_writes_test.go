package workers

import (
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A worker started the ordinary way has no leg and may have a read scope. It
// records what it has read either way, the coordinator does not write a
// worker's rows, and each reader is told what its statement does.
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
	insert := func(summary, ref string) string {
		return `sqlite3 "$db/records.db" "INSERT INTO shared_findings(summary, ref) VALUES ('` + summary + `', '` + ref + `')"`
	}

	var want []string
	for agent, profile := range profiles {
		f.scripts.Push(agent, commandCall(uuid.NewString(), "cat main.go"), commandCall(uuid.NewString(), insert("unread", "never-read.go")),
			commandCall(uuid.NewString(), insert(agent, "main.go")), delivers("complete", "Wrote a finding"))
		f.start(agent, agent, "Record what main does")
		f.drain()
		session := childOf(agent)
		want = append(want, agent)
		if !canWrite(session, profile, recordrelations.SharedFindings, "summary") {
			t.Errorf("%s is not told that it can write findings", agent)
		}
		if canWrite(session, profile, recordrelations.Workers, "name", "agent_type", "brief") {
			t.Errorf("%s is told that it can start workers", agent)
		}
		f.accountAny("finding of " + agent + " read")
	}

	if canWrite(f.sess.ID, prompts.CoordinatorProfileID, recordrelations.SharedFindings, "summary") {
		t.Error("the coordinator is told that it can write a worker's findings")
	}
	if !canWrite(f.sess.ID, prompts.CoordinatorProfileID, recordrelations.Workers, "name", "agent_type", "brief") {
		t.Error("the coordinator is not told that it can start workers")
	}
	if out := coordinatorReads(t, f.h, f.scripts, f.sess.ID, insert("coordinator", "main.go")); out.Status == 0 {
		t.Errorf("the coordinator wrote a worker's finding: %+v", out)
	}
	recorded, err := findings.NewSQLStore(f.h.DB).List(f.ctx, f.sess.ID, 10)
	testutil.FailErr(t, "list findings", err)
	var got []string
	for _, finding := range recorded {
		got = append(got, finding.Summary)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("findings = %v, want %v", got, want)
	}
}
