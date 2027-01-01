package workermessaging_test

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/findings/findingstest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	anchortestsetup "github.com/lycaon/lycaon/internal/testsetup/anchor"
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

func TestEachSideGetsOnlyItsDirection(t *testing.T) {
	f := newDeliveryFixture(t)
	f.send(t, f.coord, "in-1", "also fix the caller", false)
	f.send(t, f.child, "out-1", "the encoding is the real defect", true)

	toWorker, err := f.delivery.PrepareMessages(t.Context(), childSession)
	testutil.FailErr(t, "worker page", err)
	if toWorker.Recipient != inject.RecipientWorker || len(toWorker.Lines) != 1 || toWorker.Lines[0].Body != "also fix the caller" {
		t.Fatalf("worker page = %+v", toWorker)
	}
	toCoord, err := f.delivery.PrepareMessages(t.Context(), coordSession)
	testutil.FailErr(t, "coordinator page", err)
	if toCoord.Recipient != inject.RecipientCoordinator || len(toCoord.Lines) != 1 ||
		toCoord.Lines[0].Worker != "parser" || !toCoord.Lines[0].NeedsReply {
		t.Fatalf("coordinator page = %+v", toCoord)
	}
}

// An answer to several messages names each of them where it is read, and counts for the page as long as it reads.
func TestAnAnswerNamesEveryMessageItAnswers(t *testing.T) {
	anchortestsetup.Install()
	f := newDeliveryFixture(t)
	f.send(t, f.child, "ask-1", "which encoding?", true)
	f.send(t, f.child, "ask-2", "which headers?", true)
	_, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "answer"}, f.workerID, workerrecords.MessageSpec{Body: "utf-8, all of them", ReplyTo: []int64{1, 2}})
	testutil.FailErr(t, "answer", err)
	page, err := f.delivery.PrepareMessages(t.Context(), childSession)
	testutil.FailErr(t, "worker page", err)
	if len(page.Lines) != 1 || !slices.Equal(page.Lines[0].ReplyTo, []int64{1, 2}) {
		t.Fatalf("worker page = %+v", page)
	}
	reader, err := prompts.DeclaredReader(nil, "implementer")
	testutil.FailErr(t, "reader", err)
	block, err := inject.RenderWorkerMessagesBlock(t.Context(), promptstest.InjectRenderer(t), reader, "child", page.Recipient, page.Lines, page.More, page.Notes)
	testutil.FailErr(t, "render", err)
	line := page.Lines[0]
	if want := workerrecords.FramedMessageBytes(workerrecords.Message{Seq: line.Seq, Body: line.Body, ReplyTo: line.ReplyTo}, ""); len(block.Messages) != want {
		t.Fatalf("%q is %d bytes, counted as %d", block.Messages, len(block.Messages), want)
	}
}

// A failed request replays the page; a committed one is not shown again, even
// in a new context generation: the coordinator's cursor carries across them.
func TestPagesReplayUntilCommittedAndAfterCompaction(t *testing.T) {
	f := newDeliveryFixture(t)
	f.send(t, f.child, "out-1", "first", false)
	first, err := f.delivery.PrepareMessages(t.Context(), coordSession)
	testutil.FailErr(t, "prepare", err)
	replay, err := f.delivery.PrepareMessages(t.Context(), coordSession)
	testutil.FailErr(t, "replay", err)
	if len(replay.Pending) != 1 || replay.Pending[0] != first.Pending[0] || len(replay.Lines) != 1 {
		t.Fatalf("replay = %+v, first = %+v", replay, first)
	}
	testutil.FailErr(t, "commit", f.delivery.CommitMessages(t.Context(), "coord", "resp-1", first.Pending))
	after, err := f.delivery.PrepareMessages(t.Context(), coordSession)
	testutil.FailErr(t, "after commit", err)
	if len(after.Lines) != 0 {
		t.Fatalf("committed message shown again: %+v", after)
	}
	compacted := &api.Session{ID: "coord", CompactionGeneration: 1}
	again, err := f.delivery.PrepareMessages(t.Context(), compacted)
	testutil.FailErr(t, "after compaction", err)
	if len(again.Lines) != 0 {
		t.Fatalf("new generation page = %+v", again)
	}
}

func TestCoordinatorPagesAreBoundedAcrossWorkers(t *testing.T) {
	f := newDeliveryFixture(t)
	for i := range 40 {
		f.send(t, f.child, "out-"+strconv.Itoa(i), "note "+strconv.Itoa(i), false)
	}
	page, err := f.delivery.PrepareMessages(t.Context(), coordSession)
	testutil.FailErr(t, "prepare", err)
	if len(page.Lines) != 32 || page.Lines[0].Seq != 1 || !page.More {
		t.Fatalf("one worker's page = %d lines from %d, more %v", len(page.Lines), page.Lines[0].Seq, page.More)
	}
}

// A child session with no worker record, such as a job-only child, gets no page.
func TestJobOnlyChildGetsNoPage(t *testing.T) {
	f := newDeliveryFixture(t)
	page, err := f.delivery.PrepareMessages(t.Context(), &api.Session{ID: "bare-child", ParentSessionID: "coord"})
	testutil.FailErr(t, "prepare", err)
	if len(page.Lines) != 0 || len(page.Pending) != 0 {
		t.Fatalf("job-only child page = %+v", page)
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
	fStore := findingstest.Over(f.db, findings.NewSQLStore(f.db))
	for i := range 15 {
		_, err := fStore.Append(t.Context(), "coord", "parser", fmt.Sprintf("finding %d", i), "a.go", "")
		testutil.FailErr(t, "append finding", err)
	}
	testutil.FailErr(t, "commit finding delivery", fStore.CommitDelivery(t.Context(), "job-1", "resp-1", findings.Delivery{Cursor: 8}))

	page1, err := f.delivery.PrepareMessages(t.Context(), coordSession)
	testutil.FailErr(t, "prepare saturated page", err)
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
		p, pErr := f.delivery.PrepareMessages(t.Context(), coordSession)
		testutil.FailErr(t, "drain page", pErr)
		if len(p.Lines) == 0 {
			break
		}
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

func TestOversizedExceptionAllowedOncePerCoordinatorRequest(t *testing.T) {
	for _, workerCount := range []int{2, 3} {
		t.Run(fmt.Sprintf("%d_workers", workerCount), func(t *testing.T) {
			f := newDeliveryFixture(t)
			now := timelayout.Format(time.Now().UTC())
			type workerHandle struct {
				name  string
				id    string
				actor workerrecords.Actor
			}
			workers := []workerHandle{{name: "parser", id: f.workerID, actor: f.child}}
			for i := 1; i < workerCount; i++ {
				name := fmt.Sprintf("worker-%d", i+1)
				childID := fmt.Sprintf("child-%d", i+1)
				jobID := fmt.Sprintf("job-%d", i+1)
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
				workers = append(workers, workerHandle{
					name: name, id: w.WorkerID,
					actor: workerrecords.Actor{SessionID: childID, Role: workerrecords.RoleWorker, PrincipalID: childID},
				})
			}

			// Seed historical messages larger than the current write limit and the per-worker share.
			const msgSize = 9000
			wantPerWorker := map[string][]string{}
			for wi, w := range workers {
				for mi := range 2 {
					prefix := fmt.Sprintf("%s-m%d:", w.name, mi+1)
					body := prefix + strings.Repeat(strconv.Itoa(wi), msgSize-len(prefix))
					id := fmt.Sprintf("op-%d-%d", wi, mi)
					err := db.New(f.db).InsertWorkerMessage(t.Context(), db.InsertWorkerMessageParams{
						ID: id, WorkerID: w.id, Seq: int64(mi + 1),
						SenderRole: string(w.actor.Role), SenderID: w.actor.PrincipalID,
						RecipientRole: string(workerrecords.RoleCoordinator), Kind: string(workerrecords.MessageNote),
						Body: body, OperationID: id, CreatedAt: now,
					})
					testutil.FailErr(t, "append "+prefix, err)
					wantPerWorker[w.name] = append(wantPerWorker[w.name], body)
				}
			}

			gotPerWorker := map[string][]string{}
			totalExpected := workerCount * 2
			delivered := 0
			for req := 0; delivered < totalExpected; req++ {
				if req > totalExpected+2 {
					t.Fatalf("delivery did not converge after %d requests (got %d/%d)", req, delivered, totalExpected)
				}
				page, err := f.delivery.PrepareMessages(t.Context(), coordSession)
				testutil.FailErr(t, "prepare", err)
				if len(page.Lines) == 0 {
					t.Fatalf("request %d returned empty page with %d/%d delivered", req, delivered, totalExpected)
				}
				totalBytes := 0
				for _, l := range page.Lines {
					totalBytes += len(l.Body) + len(l.ArtifactRef)
					gotPerWorker[l.Worker] = append(gotPerWorker[l.Worker], l.Body)
				}
				if totalBytes > workerrecords.MaxHistoryPageBytes {
					t.Fatalf("request %d exceeded byte cap: %d > %d (%d lines)", req, totalBytes, workerrecords.MaxHistoryPageBytes, len(page.Lines))
				}
				if len(page.Lines) != 1 || len(page.Pending) != 1 {
					t.Fatalf("request %d delivered %d lines / %d pages, want 1 oversized message alone", req, len(page.Lines), len(page.Pending))
				}
				delivered += len(page.Lines)
				if delivered < totalExpected && !page.More {
					t.Fatalf("request %d left %d unread messages without setting More", req, totalExpected-delivered)
				}
				if delivered == totalExpected && page.More {
					t.Fatalf("final request %d still set More", req)
				}
				testutil.FailErr(t, "commit", f.delivery.CommitMessages(t.Context(), "coord", fmt.Sprintf("response-%d", req), page.Pending))
			}

			for name, want := range wantPerWorker {
				got := gotPerWorker[name]
				if len(got) != len(want) {
					t.Fatalf("worker %s delivered %d messages, want %d", name, len(got), len(want))
				}
				for i := range want {
					if got[i] != want[i] {
						t.Fatalf("worker %s message %d mismatch", name, i)
					}
				}
			}
		})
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
	// A worker gets its session from its first round's job.
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-own', ?, 'child', 'grandchild', 'implementer', 'running', 'p', 'b', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert its job", err)
	_, err = f.records.AdmitRound(t.Context(), coordinating, workerrecords.Op{ID: "admit-own"}, own.WorkerID, workerrecords.RoundSpec{JobID: "job-own", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit its round", err)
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
	kept := 0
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
		first := map[workerrecords.ReadSource]workerrecords.MessageRead{}
		for source, message := range received {
			reads, err := f.records.Messages.Reads(t.Context(), message.actor, message.worker, "child")
			testutil.FailErr(t, "reads of the first answer", err)
			if read, ok := reads[message.seq]; ok {
				first[source] = read
				kept++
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
			if was, ok := first[source]; ok && got != was {
				t.Errorf("the next answer changed the read %+v to %+v", was, got)
			}
		}
	}
	if kept == 0 {
		t.Error("no answer was recorded in part")
	}
}
