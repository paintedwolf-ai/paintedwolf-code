package workermessaging_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/promptassembly"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// transcript is the stored conversation without the host's screening.
type transcript struct{ store.TranscriptRepository }

func (s transcript) Append(ctx context.Context, sessionID string, messages ...api.Message) error {
	return s.AppendMessages(ctx, sessionID, messages...)
}

func newDelivery(t *testing.T, sqlDB *db.Store) *workermessaging.Delivery {
	t.Helper()
	anchors, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchors", err)
	anchor.SetDefaultRegistry(anchors)
	t.Cleanup(func() { anchor.SetDefaultRegistry(nil) })
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("caller unavailable")
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: filepath.Join(filepath.Dir(file), "..", "..")})
	return &workermessaging.Delivery{
		Records: workerrecords.New(sqlDB), Transcript: transcript{store.NewSQL(sqlDB).Transcript}, Injects: prompts.NewInjectRenderer(engine),
	}
}

type deliveryFixture struct {
	db         *db.Store
	records    *workerrecords.Store
	delivery   *workermessaging.Delivery
	transcript store.TranscriptRepository
	coord      workerrecords.Actor
	child      workerrecords.Actor
	workerID   string
	// woken lists the coordinators woken by a question, with its job.
	woken []string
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
	delivery := newDelivery(t, sqlDB)
	f := &deliveryFixture{
		db: sqlDB, records: delivery.Records, delivery: delivery, transcript: store.NewSQL(sqlDB).Transcript,
		coord: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
		child: workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleWorker, PrincipalID: "child"},
	}
	w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "parser", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child"})
	testutil.FailErr(t, "create worker", err)
	f.workerID = w.WorkerID
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-1', ?, 'coord', 'child', 'implementer', 'running', 'p', 'b', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert job", err)
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	return f
}

func (f *deliveryFixture) send(t *testing.T, from workerrecords.Actor, op, body string, needsReply bool) string {
	t.Helper()
	m, err := f.records.AppendMessage(t.Context(), from, workerrecords.Op{ID: op}, f.workerID, workerrecords.MessageSpec{Body: body, NeedsReply: needsReply})
	testutil.FailErr(t, "send "+op, err)
	return m.ID
}

// take stores what is due and answers one request that carried the conversation.
func (f *deliveryFixture) take(t *testing.T) []string {
	t.Helper()
	taken, err := f.delivery.TakeInstructions(t.Context(), "child")
	testutil.FailErr(t, "take instructions", err)
	return messageIDs(taken)
}

func (f *deliveryFixture) conversation(t *testing.T) []api.Message {
	t.Helper()
	rows, err := f.transcript.GetMessages(t.Context(), "child")
	testutil.FailErr(t, "read conversation", err)
	return rows
}

func (f *deliveryFixture) answer(t *testing.T, response string, delivered []api.Message) {
	t.Helper()
	testutil.FailErr(t, "commit "+response, f.delivery.CommitMessages(t.Context(), "child", response, assembly.MessageReads{Placed: assembly.DeliveredInstructions(delivered)}))
}

func messageIDs(messages []api.Message) []string {
	var out []string
	for _, m := range messages {
		out = append(out, m.ID)
	}
	return out
}

var (
	coordSession = &api.Session{ID: "coord"}
	childSession = &api.Session{ID: "child", ParentSessionID: "coord"}
)

func TestEachInstructionEntersTheConversationOnceInTheOrderSent(t *testing.T) {
	f := newDeliveryFixture(t)
	first := f.send(t, f.coord, "in-1", "also fix the caller", false)
	f.send(t, f.child, "out-1", "the encoding is the real defect", true)
	second := f.send(t, f.coord, "in-2", "leave the tests alone", false)
	if got := f.take(t); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("placed %v, want %v", got, []string{first, second})
	}
	// Neither an unanswered request nor an answered one places them again.
	if got := f.take(t); len(got) != 0 {
		t.Fatalf("placed again before an answer: %v", got)
	}
	f.answer(t, "resp-1", f.conversation(t))
	third := f.send(t, f.coord, "in-3", "stop after the parser", false)
	if got := f.take(t); !slices.Equal(got, []string{third}) {
		t.Fatalf("placed %v after an answer, want only %s", got, third)
	}
	rows := f.conversation(t)
	if got := messageIDs(rows); !slices.Equal(got, []string{first, second, third}) {
		t.Fatalf("conversation = %v", got)
	}
	for _, row := range rows {
		words := row.ContentParts[len(row.ContentParts)-1]
		if row.Kind != api.MessageKindWorkerInstruction || row.Visibility != api.MessageVisibilityInternal ||
			words.Authority != api.ContentAuthorityUser || words.TrustTier != api.ContentTrustTierTrusted {
			t.Fatalf("stored instruction = %+v", row)
		}
	}
}

// A rewind that removes an instruction places it again in the order sent,
// whether the worker had been shown it whole, screened, or not at all.
func TestARewindPlacesARemovedInstructionAgain(t *testing.T) {
	f := newDeliveryFixture(t)
	whole := f.send(t, f.coord, "in-1", "also fix the caller", false)
	screened := f.send(t, f.coord, "in-2", "use the token hunter2", false)
	f.take(t)
	delivered := f.conversation(t)
	delivered[1].Content = strings.Replace(delivered[1].Content, "hunter2", "[redacted]", 1)
	f.answer(t, "resp-1", delivered)
	unread := f.send(t, f.coord, "in-3", "stop after the parser", false)
	f.take(t)
	before := f.conversation(t)

	_, err := f.db.ExecContext(t.Context(), `DELETE FROM messages WHERE session_id = 'child'`)
	testutil.FailErr(t, "remove the conversation", err)
	want := []string{whole, screened, unread}
	if got := f.take(t); !slices.Equal(got, want) {
		t.Fatalf("placed %v after the rewind, want %v", got, want)
	}
	after := f.conversation(t)
	for i, shownBefore := range []bool{true, true, false} {
		if (after[i].Content != before[i].Content) != shownBefore {
			t.Fatalf("instruction %d, shown before %v:\n%s", i, shownBefore, after[i].Content)
		}
	}
	if got := f.take(t); len(got) != 0 {
		t.Fatalf("placed twice after one rewind: %v", got)
	}
}

// Over generated sizes, answers, rewinds and request limits, every instruction
// of the running round is in the request that the worker gets or is counted by
// the line that request contains, and those in it are in the order sent.
func TestNoInstructionLeavesARequestWithoutItsLine(t *testing.T) {
	dropped, kept := 0, 0
	for seed := range uint64(8) {
		rng := rand.New(rand.NewPCG(seed, 45))
		f := newDeliveryFixture(t)
		var sent []string
		for step := range 30 {
			for range rng.IntN(3) {
				sent = append(sent, f.send(t, f.coord, fmt.Sprintf("in-%d", len(sent)), fmt.Sprintf("instruction %d %s", len(sent), strings.Repeat("x", rng.IntN(7000))), false))
			}
			if rng.IntN(6) == 0 {
				_, err := f.db.ExecContext(t.Context(), `DELETE FROM messages WHERE session_id = 'child' AND ord > ?`, rng.IntN(step+1))
				testutil.FailErr(t, "rewind", err)
			}
			f.take(t)
			testutil.FailErr(t, "append work", f.transcript.AppendMessages(t.Context(), "child", api.Message{
				ID: "work-" + strconv.Itoa(step), Role: api.MessageRoleAssistant, Content: strings.Repeat("evidence ", 200),
			}))
			history := f.conversation(t)
			_, leftOut, err := f.delivery.LeftOut(t.Context(), childSession, history)
			testutil.FailErr(t, "count left out", err)

			cfg := compaction.DefaultCompactionConfig()
			cfg.KeepRecentMessages = 1
			marked := promptassembly.MarkContextPins(childSession, history, 8192)
			fitted := compaction.DeterministicFitWithReserve(cfg, compaction.ContextMessagesFromAPI(marked), 1+rng.IntN(9000), 0)
			var present []string
			for _, row := range fitted {
				if slices.Contains(sent, row.ID) {
					present = append(present, row.ID)
				}
			}
			missing := len(sent) - len(present)
			if missing > leftOut {
				t.Fatalf("seed %d step %d: the request lacks %d instructions and its line counts %d", seed, step, missing, leftOut)
			}
			if !slices.IsSortedFunc(present, func(a, b string) int { return slices.Index(sent, a) - slices.Index(sent, b) }) {
				t.Fatalf("seed %d step %d: instructions are out of order: %v", seed, step, present)
			}
			dropped += missing
			kept += len(present)
			if rng.IntN(2) == 0 {
				f.answer(t, fmt.Sprintf("resp-%d", step), compaction.ContextMessagesToAPI(fitted, marked))
			}
		}
	}
	if dropped == 0 || kept == 0 {
		t.Fatalf("the sequences dropped %d instructions and kept %d", dropped, kept)
	}
}

// An instruction is read when an answered request carried it whole, and one
// whose words were screened is recorded as such.
func TestAPlacedInstructionIsReadOnlyFromAnAnsweredRequest(t *testing.T) {
	f := newDeliveryFixture(t)
	f.send(t, f.coord, "in-1", "also fix the caller", false)
	f.send(t, f.coord, "in-2", "use the token hunter2", false)
	f.send(t, f.coord, "in-3", "stop after the parser", false)
	f.take(t)
	delivered := f.conversation(t)[:2]
	delivered[1].Content = strings.Replace(delivered[1].Content, "hunter2", "[redacted]", 1)
	f.answer(t, "resp-1", delivered)
	reads, err := f.records.Messages.Reads(t.Context(), f.child, f.workerID, "child")
	testutil.FailErr(t, "reads", err)
	blocks, err := f.records.Messages.Blocks(t.Context(), f.child, f.workerID, "child")
	testutil.FailErr(t, "blocks", err)
	if _, blocked := blocks[2]; len(reads) != 1 || reads[1].Ref != "resp-1" || len(blocks) != 1 || !blocked {
		t.Fatalf("reads %v, blocks %v", reads, blocks)
	}
}

func TestAWorkerWithoutARunningRoundGetsNoInstruction(t *testing.T) {
	f := newDeliveryFixture(t)
	taken, err := f.delivery.TakeInstructions(t.Context(), "bare-child")
	testutil.FailErr(t, "job-only child", err)
	if len(taken) != 0 {
		t.Fatalf("job-only child got %v", messageIDs(taken))
	}
	f.send(t, f.coord, "in-1", "also fix the caller", false)
	now := timelayout.Format(time.Now().UTC())
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('result-1', 'job-1', 'complete', ?)`, now)
	testutil.FailErr(t, "insert result", err)
	_, err = db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(now), JobID: "job-1"})
	testutil.FailErr(t, "settle round", err)
	if got := f.take(t); len(got) != 0 {
		t.Fatalf("settled worker got %v", got)
	}
}

// The coordinator's status agrees with the messages sent, read and answered,
// names waiting workers by longest wait, and showing it reads nothing.
func TestCoordinatorStatusCountsUnreadAndNamesWhoWaits(t *testing.T) {
	f := newDeliveryFixture(t)
	status := func() inject.CoordinatorMessageStatus {
		got, err := f.delivery.CoordinatorStatus(t.Context(), coordSession)
		testutil.FailErr(t, "status", err)
		return got
	}
	if got := status(); !got.Empty() {
		t.Fatalf("status with no messages = %+v", got)
	}
	f.send(t, f.child, "out-1", "a note", false)
	f.send(t, f.child, "out-2", "which encoding?", true)
	for range 2 {
		if got := status(); got.UnreadMessages != 2 || got.UnreadWorkers != 1 || !slices.Equal(got.AwaitingReply, []string{"parser"}) {
			t.Fatalf("status = %+v", got)
		}
	}
	_, err := f.records.Messages.RecordOutcomes(t.Context(), f.coord, workerrecords.MessageOutcomes{Queried: []workerrecords.MessageRef{{WorkerID: f.workerID, Seq: 1}, {WorkerID: f.workerID, Seq: 2}}}, "read-1")
	testutil.FailErr(t, "read", err)
	// Reading a question does not answer it.
	if got := status(); got.UnreadMessages != 0 || got.UnreadWorkers != 0 || !slices.Equal(got.AwaitingReply, []string{"parser"}) {
		t.Fatalf("status after reading = %+v", got)
	}
}
