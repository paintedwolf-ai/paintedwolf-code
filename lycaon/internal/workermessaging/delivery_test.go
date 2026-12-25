package workermessaging_test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type deliveryFixture struct {
	db       *db.Store
	records  *workerrecords.Store
	delivery *workermessaging.Delivery
	coord    workerrecords.Actor
	child    workerrecords.Actor
	workerID string
}

func newDeliveryFixture(t *testing.T) *deliveryFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "messages.db")
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	for _, id := range []string{"child", "bare-child"} {
		_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id, mode)
			VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', ?, ?, ?, 'coord', NULL)`, id, testdbseed.DefaultProjectID, now, now, now)
		testutil.FailErr(t, "insert child", err)
	}
	records := workerrecords.New(sqlDB)
	f := &deliveryFixture{
		db: sqlDB, records: records, delivery: &workermessaging.Delivery{Records: records},
		coord: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
		child: workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleWorker, PrincipalID: "child"},
	}
	w, err := records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "parser", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child"})
	testutil.FailErr(t, "create worker", err)
	f.workerID = w.WorkerID
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-1', ?, 'coord', 'child', 'implementer', 'running', 'p', 'b', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert job", err)
	_, err = records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	return f
}

func (f *deliveryFixture) send(t *testing.T, from workerrecords.Actor, op, body string, needsReply bool) {
	t.Helper()
	_, err := f.records.AppendMessage(t.Context(), from, workerrecords.Op{ID: op}, f.workerID, workerrecords.MessageSpec{Body: body, NeedsReply: needsReply})
	testutil.FailErr(t, "send "+op, err)
}

var (
	coordSession = &api.Session{ID: "coord"}
	childSession = &api.Session{ID: "child", ParentSessionID: "coord"}
)

func singlePage(t *testing.T, pages []assembly.MessageDelivery) assembly.MessageDelivery {
	t.Helper()
	if len(pages) != 1 {
		t.Fatalf("got %d message pages, want 1: %+v", len(pages), pages)
	}
	return pages[0]
}

func TestEachSideGetsOnlyItsDirection(t *testing.T) {
	f := newDeliveryFixture(t)
	f.send(t, f.coord, "in-1", "also fix the caller", false)
	f.send(t, f.child, "out-1", "the encoding is the real defect", true)

	toWorkerPages, err := f.delivery.PrepareMessages(t.Context(), childSession)
	testutil.FailErr(t, "worker page", err)
	toWorker := singlePage(t, toWorkerPages)
	if toWorker.Recipient != inject.RecipientWorker || len(toWorker.Lines) != 1 || toWorker.Lines[0].Body != "also fix the caller" {
		t.Fatalf("worker page = %+v", toWorker)
	}
	toCoordPages, err := f.delivery.PrepareMessages(t.Context(), coordSession)
	testutil.FailErr(t, "coordinator page", err)
	toCoord := singlePage(t, toCoordPages)
	if toCoord.Recipient != inject.RecipientCoordinator || len(toCoord.Lines) != 1 ||
		toCoord.Lines[0].Worker != "parser" || !toCoord.Lines[0].NeedsReply {
		t.Fatalf("coordinator page = %+v", toCoord)
	}
}

// A failed request replays the page; a committed one is not shown again, even
// in a new context generation: the coordinator's cursor carries across them.
func TestPagesReplayUntilCommittedAndAfterCompaction(t *testing.T) {
	f := newDeliveryFixture(t)
	f.send(t, f.child, "out-1", "first", false)
	firstPages, err := f.delivery.PrepareMessages(t.Context(), coordSession)
	testutil.FailErr(t, "prepare", err)
	first := singlePage(t, firstPages)
	replayPages, err := f.delivery.PrepareMessages(t.Context(), coordSession)
	testutil.FailErr(t, "replay", err)
	replay := singlePage(t, replayPages)
	if len(replay.Pending) != 1 || replay.Pending[0] != first.Pending[0] || len(replay.Lines) != 1 {
		t.Fatalf("replay = %+v, first = %+v", replay, first)
	}
	testutil.FailErr(t, "commit", f.delivery.CommitMessages(t.Context(), "coord", "resp-1", first.Pending))
	after, err := f.delivery.PrepareMessages(t.Context(), coordSession)
	testutil.FailErr(t, "after commit", err)
	if len(after) != 0 {
		t.Fatalf("committed message shown again: %+v", after)
	}
	compacted := &api.Session{ID: "coord", CompactionGeneration: 1}
	again, err := f.delivery.PrepareMessages(t.Context(), compacted)
	testutil.FailErr(t, "after compaction", err)
	if len(again) != 0 {
		t.Fatalf("new generation page = %+v", again)
	}
}

func TestCoordinatorPagesAreBoundedAcrossWorkers(t *testing.T) {
	f := newDeliveryFixture(t)
	for i := range 40 {
		f.send(t, f.child, "out-"+strconv.Itoa(i), "note "+strconv.Itoa(i), false)
	}
	pages, err := f.delivery.PrepareMessages(t.Context(), coordSession)
	testutil.FailErr(t, "prepare", err)
	page := singlePage(t, pages)
	if len(page.Lines) != 32 || page.Lines[0].Seq != 1 || !page.More {
		t.Fatalf("one worker's page = %d lines from %d, more %v", len(page.Lines), page.Lines[0].Seq, page.More)
	}
}

// A child session with no worker record, such as a job-only child, gets no page.
func TestJobOnlyChildGetsNoPage(t *testing.T) {
	f := newDeliveryFixture(t)
	pages, err := f.delivery.PrepareMessages(t.Context(), &api.Session{ID: "bare-child", ParentSessionID: "coord"})
	testutil.FailErr(t, "prepare", err)
	if len(pages) != 0 {
		t.Fatalf("job-only child pages = %+v", pages)
	}
}

func TestMultiWorkerSaturationFairnessByteBoundsAndStreamCursorIndependence(t *testing.T) {
	f := newDeliveryFixture(t)
	now := timelayout.Format(time.Now().UTC())
	addWorker := func(name, childID, jobID string) (string, workerrecords.Actor) {
		_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id, mode)
			VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', ?, ?, ?, 'coord', NULL)`, childID, testdbseed.DefaultProjectID, now, now, now)
		testutil.FailErr(t, "insert child "+childID, err)
		w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-" + name}, workerrecords.WorkerSpec{
			Name: name, AgentType: "implementer", ScopeMode: "write", ChildSessionID: childID,
		})
		testutil.FailErr(t, "create "+name, err)
		_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, 'coord', ?, 'implementer', 'running', 'p', 'b', ?)`, jobID, testdbseed.DefaultProjectID, childID, now)
		testutil.FailErr(t, "insert job "+jobID, err)
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, w.WorkerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit "+jobID, err)
		return w.WorkerID, workerrecords.Actor{SessionID: childID, Role: workerrecords.RoleWorker, PrincipalID: childID}
	}

	wB, childB := addWorker("lexer", "child-b", "job-b")
	wC, childC := addWorker("codegen", "child-c", "job-c")

	// Parser queues 40 messages, lexer queues 3, codegen queues 3; parser must not starve lexer or codegen.
	for i := range 40 {
		f.send(t, f.child, fmt.Sprintf("p-%02d", i), fmt.Sprintf("parser note %d", i), false)
	}
	for i := range 3 {
		_, err := f.records.AppendMessage(t.Context(), childB, workerrecords.Op{ID: fmt.Sprintf("b-%02d", i)}, wB, workerrecords.MessageSpec{Body: fmt.Sprintf("lexer note %d", i)})
		testutil.FailErr(t, "lexer msg", err)
		_, err = f.records.AppendMessage(t.Context(), childC, workerrecords.Op{ID: fmt.Sprintf("c-%02d", i)}, wC, workerrecords.MessageSpec{Body: fmt.Sprintf("codegen note %d", i)})
		testutil.FailErr(t, "codegen msg", err)
	}

	// Findings store cursor is committed concurrently and must stay independent of worker messages.
	fStore := findings.NewSQLStore(f.db)
	for i := range 15 {
		_, err := fStore.Append(t.Context(), "coord", "parser", fmt.Sprintf("finding %d", i), "a.go", "")
		testutil.FailErr(t, "append finding", err)
	}
	testutil.FailErr(t, "commit finding delivery", fStore.CommitDelivery(t.Context(), "job-1", "resp-1", findings.Delivery{Cursor: 8}))

	page1Pages, err := f.delivery.PrepareMessages(t.Context(), coordSession)
	testutil.FailErr(t, "prepare saturated page", err)
	page1 := singlePage(t, page1Pages)
	byWorker := map[string]int{}
	for _, line := range page1.Lines {
		byWorker[line.Worker]++
	}
	if byWorker["parser"] == 0 || byWorker["lexer"] == 0 || byWorker["codegen"] == 0 || !page1.More {
		t.Fatalf("unfair multi-worker page: counts=%v more=%v", byWorker, page1.More)
	}
	testutil.FailErr(t, "commit page 1", f.delivery.CommitMessages(t.Context(), "coord", "resp-page-1", page1.Pending))

	// Findings cursor is untouched by message commits.
	fDel, err := fStore.Delivery(t.Context(), "job-1")
	testutil.FailErr(t, "read finding delivery", err)
	if fDel.Cursor != 8 {
		t.Fatalf("finding cursor mutated by message commit: %d", fDel.Cursor)
	}

	// Oversized worker messages respect byte cap on coordinator pages.
	wD, childD := addWorker("heavy", "child-d", "job-d")
	for i := range 4 {
		_, err := f.records.AppendMessage(t.Context(), childD, workerrecords.Op{ID: fmt.Sprintf("d-%d", i)}, wD, workerrecords.MessageSpec{Body: strings.Repeat("H", 7000)})
		testutil.FailErr(t, "heavy msg", err)
	}
	// Drain remaining parser messages first, then verify heavy page is byte-capped (< 4 messages).
	for range 3 {
		pages, pErr := f.delivery.PrepareMessages(t.Context(), coordSession)
		testutil.FailErr(t, "drain page", pErr)
		if len(pages) == 0 {
			break
		}
		p := singlePage(t, pages)
		heavyCount := 0
		for _, l := range p.Lines {
			if l.Worker == "heavy" {
				heavyCount++
			}
		}
		if heavyCount > 2 {
			t.Fatalf("byte cap did not bound heavy worker lines: got %d in one page", heavyCount)
		}
		testutil.FailErr(t, "commit drain", f.delivery.CommitMessages(t.Context(), "coord", "resp-drain", p.Pending))
	}
}

// A worker that started a worker of its own receives messages on both sides.
// When only one side of an answer could be recorded, the other stays unread and
// the next answer records it; what was recorded stays as it is.
func TestAnAnswerThatWasRecordedInPartIsCompletedByTheNext(t *testing.T) {
	f := newDeliveryFixture(t)
	now := timelayout.Format(time.Now().UTC())
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('grandchild', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'child', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert grandchild", err)
	coordinating := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleCoordinator, PrincipalID: "child"}
	own, err := f.records.CreateWorker(t.Context(), coordinating, workerrecords.Op{ID: "create-own"}, workerrecords.WorkerSpec{Name: "reader", AgentType: "implementer", ScopeMode: "read", ChildSessionID: "grandchild"})
	testutil.FailErr(t, "create the worker's worker", err)
	instruction, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "instruct"}, f.workerID, workerrecords.MessageSpec{Body: "go on"})
	testutil.FailErr(t, "instruct", err)
	report, err := f.records.AppendMessage(t.Context(), workerrecords.Actor{SessionID: "grandchild", Role: workerrecords.RoleWorker, PrincipalID: "grandchild"}, workerrecords.Op{ID: "report"}, own.WorkerID, workerrecords.MessageSpec{Body: "found it"})
	testutil.FailErr(t, "report", err)
	received := map[workerrecords.ReadSource]struct {
		actor  workerrecords.Actor
		worker string
		seq    int64
	}{
		workerrecords.ReadSourcePresented: {f.child, f.workerID, instruction.Seq},
		workerrecords.ReadSourceQuery:     {coordinating, own.WorkerID, report.Seq},
	}
	pending := []assembly.PendingMessageRead{
		{WorkerID: own.WorkerID, Seq: report.Seq, Recipient: inject.RecipientCoordinator, Outcome: assembly.MessageQueried},
		{WorkerID: f.workerID, Seq: instruction.Seq, Recipient: inject.RecipientWorker, Outcome: assembly.MessagePresented},
	}
	for refused := range received {
		_, err := f.db.ExecContext(t.Context(), `DELETE FROM worker_message_reads`)
		testutil.FailErr(t, "forget the reads", err)
		_, err = f.db.ExecContext(t.Context(), `CREATE TRIGGER refuse_read BEFORE INSERT ON worker_message_reads WHEN NEW.source = '`+string(refused)+`' BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		testutil.FailErr(t, "refuse "+string(refused), err)
		if err := f.delivery.CommitMessages(t.Context(), "child", "first", pending); err == nil {
			t.Fatalf("a refused %s read was reported as recorded", refused)
		}
		_, err = f.db.ExecContext(t.Context(), `DROP TRIGGER refuse_read`)
		testutil.FailErr(t, "accept reads", err)
		missing := received[refused]
		reads, err := f.records.Messages.Reads(t.Context(), missing.actor, missing.worker, "child")
		testutil.FailErr(t, "reads after the refusal", err)
		if _, read := reads[missing.seq]; read {
			t.Errorf("the refused %s read stands: %+v", refused, reads)
		}
		for source, message := range received {
			reads, err := f.records.Messages.Reads(t.Context(), message.actor, message.worker, "child")
			testutil.FailErr(t, "reads of the first answer", err)
			if read, ok := reads[message.seq]; ok {
				t.Errorf("refusing %s left %s read recorded: %+v", refused, source, read)
			}
		}
		testutil.FailErr(t, "record the next answer", f.delivery.CommitMessages(t.Context(), "child", "second", pending))
		for source, message := range received {
			reads, err := f.records.Messages.Reads(t.Context(), message.actor, message.worker, "child")
			testutil.FailErr(t, "reads", err)
			got := reads[message.seq]
			if got.Source != source {
				t.Errorf("after a refused %s read, message %d was read by %q, want %q", refused, message.seq, got.Source, source)
			}
		}
	}
}

// A worker that started its own worker receives both instructions from its
// parent and reports from its own worker in PrepareMessages, while its parent
// sees neither the grandchild's reports nor the middle worker's instructions.
func TestWorkerWithOwnWorkersReceivesBothSidesAndCommitsBoth(t *testing.T) {
	f := newDeliveryFixture(t)
	now := timelayout.Format(time.Now().UTC())
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('grandchild', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'child', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert grandchild", err)
	coordinating := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleCoordinator, PrincipalID: "child"}
	grandchild := workerrecords.Actor{SessionID: "grandchild", Role: workerrecords.RoleWorker, PrincipalID: "grandchild"}
	own, err := f.records.CreateWorker(t.Context(), coordinating, workerrecords.Op{ID: "create-own"}, workerrecords.WorkerSpec{
		Name: "reader", AgentType: "implementer", ScopeMode: "read", ChildSessionID: "grandchild",
	})
	testutil.FailErr(t, "create nested worker", err)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-gc', ?, 'child', 'grandchild', 'implementer', 'running', 'p', 'b', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert grandchild job", err)
	_, err = f.records.AdmitRound(t.Context(), coordinating, workerrecords.Op{ID: "admit-gc"}, own.WorkerID, workerrecords.RoundSpec{JobID: "job-gc", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit grandchild round", err)

	f.send(t, f.coord, "in-parent", "check the nested output", false)
	_, err = f.records.AppendMessage(t.Context(), grandchild, workerrecords.Op{ID: "out-gc"}, own.WorkerID, workerrecords.MessageSpec{
		Body: "which format should I use?", NeedsReply: true,
	})
	testutil.FailErr(t, "grandchild report", err)

	// Root coordinator must not see grandchild's report.
	rootPages, err := f.delivery.PrepareMessages(t.Context(), coordSession)
	testutil.FailErr(t, "root prepare", err)
	if len(rootPages) != 0 {
		t.Fatalf("root saw grandchild messages: %+v", rootPages)
	}

	// Middle worker sees both its parent's instruction and its own worker's report.
	pages, err := f.delivery.PrepareMessages(t.Context(), childSession)
	testutil.FailErr(t, "child prepare", err)
	if len(pages) != 2 {
		t.Fatalf("child got %d pages, want 2: %+v", len(pages), pages)
	}
	if pages[0].Recipient != inject.RecipientWorker || len(pages[0].Lines) != 1 || pages[0].Lines[0].Body != "check the nested output" {
		t.Fatalf("worker side = %+v", pages[0])
	}
	if pages[1].Recipient != inject.RecipientCoordinator || len(pages[1].Lines) != 1 ||
		pages[1].Lines[0].Worker != "reader" || pages[1].Lines[0].Body != "which format should I use?" || !pages[1].Lines[0].NeedsReply {
		t.Fatalf("coordinator side = %+v", pages[1])
	}

	// Commit both sides together and verify neither replays.
	var pending []assembly.PendingMessageRead
	for _, p := range pages {
		pending = append(pending, p.Pending...)
	}
	testutil.FailErr(t, "commit both", f.delivery.CommitMessages(t.Context(), "child", "resp-both", pending))
	after, err := f.delivery.PrepareMessages(t.Context(), childSession)
	testutil.FailErr(t, "after commit", err)
	if len(after) != 0 {
		t.Fatalf("committed nested pages replayed: %+v", after)
	}

	// Child's answer reaches grandchild; grandchild's parent is child.
	_, err = f.records.AppendMessage(t.Context(), coordinating, workerrecords.Op{ID: "reply-gc"}, own.WorkerID, workerrecords.MessageSpec{
		Body: "use json", ReplyTo: []int64{1},
	})
	testutil.FailErr(t, "reply to grandchild", err)
	gcPages, err := f.delivery.PrepareMessages(t.Context(), &api.Session{ID: "grandchild", ParentSessionID: "child"})
	testutil.FailErr(t, "grandchild prepare", err)
	gcPage := singlePage(t, gcPages)
	if gcPage.Recipient != inject.RecipientWorker || len(gcPage.Lines) != 1 || gcPage.Lines[0].Body != "use json" {
		t.Fatalf("grandchild page = %+v", gcPage)
	}
}

func TestCommitMessagesRollsBackFirstSideWhenSecondFails(t *testing.T) {
	f := newDeliveryFixture(t)
	now := timelayout.Format(time.Now().UTC())
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('grandchild', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'child', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert grandchild", err)
	coordinating := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleCoordinator, PrincipalID: "child"}
	grandchild := workerrecords.Actor{SessionID: "grandchild", Role: workerrecords.RoleWorker, PrincipalID: "grandchild"}
	own, err := f.records.CreateWorker(t.Context(), coordinating, workerrecords.Op{ID: "create-gc"}, workerrecords.WorkerSpec{
		Name: "reader", AgentType: "implementer", ScopeMode: "read", ChildSessionID: "grandchild",
	})
	testutil.FailErr(t, "create nested worker", err)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-gc', ?, 'child', 'grandchild', 'implementer', 'running', 'p', 'b', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert grandchild job", err)
	_, err = f.records.AdmitRound(t.Context(), coordinating, workerrecords.Op{ID: "admit-gc"}, own.WorkerID, workerrecords.RoundSpec{JobID: "job-gc", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit grandchild round", err)

	f.send(t, f.coord, "in-parent", "do not lose this instruction", false)
	_, err = f.records.AppendMessage(t.Context(), grandchild, workerrecords.Op{ID: "out-gc"}, own.WorkerID, workerrecords.MessageSpec{
		Body: "sub-worker report", NeedsReply: true,
	})
	testutil.FailErr(t, "grandchild report", err)

	childSession := &api.Session{ID: "child", ParentSessionID: "coord"}
	pages, err := f.delivery.PrepareMessages(t.Context(), childSession)
	testutil.FailErr(t, "prepare both sides", err)
	if len(pages) != 2 {
		t.Fatalf("got %d pages, want 2", len(pages))
	}

	// Valid worker-side read followed by a failing coordinator-side read must roll back both.
	badPending := append([]assembly.PendingMessageRead{}, pages[0].Pending...)
	badPending = append(badPending, assembly.PendingMessageRead{
		WorkerID:  own.WorkerID,
		Seq:       9999,
		Recipient: inject.RecipientCoordinator,
		Outcome:   assembly.MessagePresented,
	})
	if err := f.delivery.CommitMessages(t.Context(), "child", "resp-fail", badPending); err == nil {
		t.Fatalf("CommitMessages err = nil, want failure on bad second side")
	}

	replay, err := f.delivery.PrepareMessages(t.Context(), childSession)
	testutil.FailErr(t, "prepare after failed commit", err)
	if len(replay) != 2 {
		t.Fatalf("replay got %d pages, want 2: %+v", len(replay), replay)
	}
	if len(replay[0].Lines) != 1 || replay[0].Lines[0].Body != "do not lose this instruction" {
		t.Fatalf("worker side lost after failed second side: %+v", replay[0])
	}
	if len(replay[1].Lines) != 1 || replay[1].Lines[0].Body != "sub-worker report" {
		t.Fatalf("coordinator side missing after failed commit: %+v", replay[1])
	}
}

func TestPrepareMessagesSharesOneRequestBudgetFairlyAcrossBothSides(t *testing.T) {
	f := newDeliveryFixture(t)
	now := timelayout.Format(time.Now().UTC())
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('grandchild', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'child', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert grandchild", err)
	coordinating := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleCoordinator, PrincipalID: "child"}
	grandchild := workerrecords.Actor{SessionID: "grandchild", Role: workerrecords.RoleWorker, PrincipalID: "grandchild"}
	own, err := f.records.CreateWorker(t.Context(), coordinating, workerrecords.Op{ID: "create-gc-budget"}, workerrecords.WorkerSpec{
		Name: "reader", AgentType: "implementer", ScopeMode: "read", ChildSessionID: "grandchild",
	})
	testutil.FailErr(t, "create nested worker", err)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-gc-b', ?, 'child', 'grandchild', 'implementer', 'running', 'p', 'b', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert grandchild job", err)
	_, err = f.records.AdmitRound(t.Context(), coordinating, workerrecords.Op{ID: "admit-gc-b"}, own.WorkerID, workerrecords.RoundSpec{JobID: "job-gc-b", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit grandchild round", err)

	body := strings.Repeat("x", 900)
	for i := 1; i <= 20; i++ {
		f.send(t, f.coord, fmt.Sprintf("w-%d", i), fmt.Sprintf("parent-%02d %s", i, body), false)
		_, err := f.records.AppendMessage(t.Context(), grandchild, workerrecords.Op{ID: fmt.Sprintf("gc-%d", i)}, own.WorkerID, workerrecords.MessageSpec{
			Body: fmt.Sprintf("sub-%02d %s", i, body),
		})
		testutil.FailErr(t, "append grandchild msg", err)
	}

	childSession := &api.Session{ID: "child", ParentSessionID: "coord"}
	pages, err := f.delivery.PrepareMessages(t.Context(), childSession)
	testutil.FailErr(t, "prepare shared budget", err)
	if len(pages) != 2 {
		t.Fatalf("got %d pages, want 2", len(pages))
	}
	totalLines := len(pages[0].Lines) + len(pages[1].Lines)
	if totalLines > 32 {
		t.Fatalf("total lines = %d (%d + %d), want <= 32", totalLines, len(pages[0].Lines), len(pages[1].Lines))
	}
	if len(pages[0].Lines) == 0 || len(pages[1].Lines) == 0 {
		t.Fatalf("expected fair share for both sides, got worker=%d coord=%d", len(pages[0].Lines), len(pages[1].Lines))
	}
	if !pages[0].More || !pages[1].More {
		t.Fatalf("expected More=true on both sides when capped, got worker=%v coord=%v", pages[0].More, pages[1].More)
	}
	totalBytes := 0
	for _, p := range pages {
		for _, l := range p.Lines {
			totalBytes += len(l.Body)
		}
	}
	if totalBytes > workerrecords.MaxHistoryPageBytes {
		t.Fatalf("total body bytes = %d, want <= %d", totalBytes, workerrecords.MaxHistoryPageBytes)
	}
}

func TestFullSizeInstructionNeverStarvesBehindOwnWorkers(t *testing.T) {
	f := newDeliveryFixture(t)
	now := timelayout.Format(time.Now().UTC())
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('grandchild', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'child', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert grandchild", err)
	coordinating := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleCoordinator, PrincipalID: "child"}
	grandchild := workerrecords.Actor{SessionID: "grandchild", Role: workerrecords.RoleWorker, PrincipalID: "grandchild"}
	own, err := f.records.CreateWorker(t.Context(), coordinating, workerrecords.Op{ID: "create-gc-starve"}, workerrecords.WorkerSpec{
		Name: "reader", AgentType: "implementer", ScopeMode: "read", ChildSessionID: "grandchild",
	})
	testutil.FailErr(t, "create nested worker", err)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-gc-s', ?, 'child', 'grandchild', 'implementer', 'running', 'p', 'b', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert grandchild job", err)
	_, err = f.records.AdmitRound(t.Context(), coordinating, workerrecords.Op{ID: "admit-gc-s"}, own.WorkerID, workerrecords.RoundSpec{JobID: "job-gc-s", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit grandchild round", err)

	childSession := &api.Session{ID: "child", ParentSessionID: "coord"}
	// Send a full-size instruction (at MaxMessageBodyBytes framed) on every round
	// while the own worker floods the coordinator side with large messages.
	for round := 1; round <= 3; round++ {
		overhead := workerrecords.FramedMessageBytes(workerrecords.Message{Seq: int64(round), Body: ""}, "")
		fullBody := fmt.Sprintf("r%d-", round) + strings.Repeat("A", workerrecords.MaxMessageBodyBytes-overhead-3)
		f.send(t, f.coord, fmt.Sprintf("full-in-%d", round), fullBody, false)
		for j := 1; j <= 4; j++ {
			_, err := f.records.AppendMessage(t.Context(), grandchild, workerrecords.Op{ID: fmt.Sprintf("gc-flood-%d-%d", round, j)}, own.WorkerID, workerrecords.MessageSpec{
				Body: fmt.Sprintf("flood-%d-%d %s", round, j, strings.Repeat("B", 3500)),
			})
			testutil.FailErr(t, "append flood", err)
		}

		pages, err := f.delivery.PrepareMessages(t.Context(), childSession)
		testutil.FailErr(t, fmt.Sprintf("prepare round %d", round), err)
		if len(pages) != 2 {
			t.Fatalf("round %d: got %d pages, want 2", round, len(pages))
		}
		if pages[0].Recipient != inject.RecipientWorker || len(pages[0].Lines) != 1 || pages[0].Lines[0].Body != fullBody {
			t.Fatalf("round %d: full-size instruction starved or wrong: len=%d", round, len(pages[0].Lines))
		}
		if pages[1].Recipient != inject.RecipientCoordinator || len(pages[1].Lines) == 0 {
			t.Fatalf("round %d: coordinator side got no lines: %+v", round, pages[1])
		}
		var pending []assembly.PendingMessageRead
		for _, p := range pages {
			pending = append(pending, p.Pending...)
		}
		testutil.FailErr(t, fmt.Sprintf("commit round %d", round), f.delivery.CommitMessages(t.Context(), "child", fmt.Sprintf("resp-s-%d", round), pending))
	}
}
