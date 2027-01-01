package worker

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/pkg/api"
)

type answerStubQueue struct {
	WorkerQueue
	WorkerTasks
	task *api.WorkerTask
}

func (q *answerStubQueue) Get(id string) (*api.WorkerTask, bool) {
	if q.task != nil && q.task.ID == id {
		return q.task, true
	}
	return nil, false
}

func (q *answerStubQueue) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, ok := q.Get(id)
	return task, ok, nil
}

// hiddenQuestions are the jobs whose question no request has shown.
type hiddenQuestions map[string]bool

func (h hiddenQuestions) Has(_, jobID string, _ api.WorkerDecisionRequest) bool { return !h[jobID] }

// answerBench commits answers as rows of one coordinator's command.
type answerBench struct {
	db      *db.Store
	session string
	rows    *DecisionAnswerRows
	hidden  hiddenQuestions
	calls   int
}

func newAnswerBench(database *db.Store, session string, queue *SQLQueue, ops *workerops.Service) *answerBench {
	b := &answerBench{db: database, session: session, hidden: hiddenQuestions{}}
	b.rows = &DecisionAnswerRows{
		Database: database, Queue: queue, Decisions: decisions.NewSQL(database), Workers: ops, Shown: b.hidden,
		Resolver: NewSQLDecisionResolver(sessionstore.NewSQL(database), queue),
		UserAnswered: func(_ context.Context, _, question string) (bool, error) {
			return question == "answered-by-user", nil
		},
	}
	return b
}

// answer commits one answer and returns a refusal as the reject it becomes.
func (b *answerBench) answer(t *testing.T, requestID, answer, relayed string) error {
	t.Helper()
	b.calls++
	values := map[string]any{"request_id": requestID, "answer": answer}
	if relayed != "" {
		values["relayed_question_id"] = relayed
	}
	relation, _ := recordrelations.Lookup(string(recordrelations.DecisionAnswers))
	op, ok := relation.Write.OperationByID("decision_answers.insert")
	if !ok {
		t.Fatal("decision_answers takes no insert")
	}
	request := op.Request(recordrelations.DecisionAnswers, recordrelations.WriteRequest{Op: recordrelations.RequestInsert, Values: values})
	store := recordcommits.New(b.db, db.New(b.db), recordcommits.Options{Services: map[string]recordcommits.Service{request.Service: b.rows}, Roots: committedRoots{}})
	id := "answer-" + string(rune('a'+b.calls))
	call := store.Begin(b.session, id, "coordinator")
	proposal, err := call.Propose(t.Context(), id, []recordrelations.WriteRequest{request}, recordcommits.Admission{
		Admit: func(context.Context, []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
			return map[string]recordcommits.Preparer{request.Service: b.rows}, nil
		},
	})
	if err == nil {
		var record recordcommits.Record
		record, err = call.Commit(t.Context(), proposal)
		_, endErr := call.End(t.Context())
		err = errors.Join(err, record.Err(), endErr)
	}
	if refused, ok := errors.AsType[*recordrelations.RequestRefusedError](err); ok {
		return &toolrejection.ToolReject{Code: refused.Code, Data: refused.Data}
	}
	return err
}

// asking suspends the fixture's worker on a question.
func asking(t *testing.T, f *workerToolsFixture, question api.WorkerDecisionRequest) api.WorkerDecisionRequest {
	t.Helper()
	f.deliver(t, "job-1")
	_, err := f.instruct(t, "call-1", map[string]any{"worker_id": "surveyor", "text": "check the encoder"})
	testutil.FailErr(t, "instruct", err)
	question.ChildSessionID, question.WorkerID = "child", latestJob(t, f.db)
	stored, err := f.decisions.Put(t.Context(), question)
	testutil.FailErr(t, "ask", err)
	_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'held', hold_reason = 'decision' WHERE id = ?`, question.WorkerID)
	testutil.FailErr(t, "suspend the round", err)
	return stored
}

// lastAnswer is the answer the worker reads next.
func (b *answerBench) lastAnswer(t *testing.T, child string) api.WorkflowFeedbackMeta {
	t.Helper()
	messages, err := sessionstore.NewSQL(b.db).Transcript.GetMessages(t.Context(), child)
	testutil.FailErr(t, "read the worker's chat", err)
	for _, m := range slices.Backward(messages) {
		if feedback, ok := DecisionAnswerFromMessage(m); ok {
			return feedback
		}
	}
	t.Fatal("the worker got no answer")
	return api.WorkflowFeedbackMeta{}
}

// An offered option is chosen by its text or number and anything else is the
// answer as written, including a number when nothing was offered.
func TestAnAnswerReachesTheWorkerAsMeant(t *testing.T) {
	for name, c := range map[string]struct {
		options         []string
		answer, relayed string
		want, by        string
		responseType    api.FeedbackResponseType
	}{
		"by number":    {[]string{"do A", "do B"}, "2", "", "do B", DecisionResolvedByCoordinator, api.FeedbackResponseSingleChoice},
		"by text":      {[]string{"do A", "do B"}, "DO a", "", "do A", DecisionResolvedByCoordinator, api.FeedbackResponseSingleChoice},
		"own words":    {[]string{"do A", "do B"}, "Option 2, but keep both paths", "", "Option 2, but keep both paths", DecisionResolvedByCoordinator, api.FeedbackResponseSingleChoice},
		"open":         {nil, "2", "", "2", DecisionResolvedByCoordinator, api.FeedbackResponseText},
		"from user":    {nil, "UTF-8", "answered-by-user", "UTF-8", DecisionResolvedByUser, api.FeedbackResponseText},
		"not the user": {nil, "UTF-8", "still-open", "UTF-8", DecisionResolvedByCoordinator, api.FeedbackResponseText},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWorkerToolsFixture(t)
			b := newAnswerBench(f.db, "coord", f.queue, f.ops)
			asked := asking(t, f, api.WorkerDecisionRequest{Question: "Refactor or work around?", Options: c.options, BlockerClass: api.WorkerBlockerDecision})
			testutil.FailErr(t, "answer", b.answer(t, asked.DecisionID, c.answer, c.relayed))
			if got := b.lastAnswer(t, "child"); got.Answer != c.want || got.ResolvedBy != c.by || got.ResponseType != c.responseType {
				t.Errorf("the worker reads %+v", got)
			}
			if job, _ := f.queue.reads.Get(asked.WorkerID); job == nil || job.Status != api.WorkerStatusPending {
				t.Errorf("the answered round is %+v", job)
			}
			wantReject(t, b.answer(t, asked.DecisionID, "again", ""), policycode.DecisionNotFound.String())
		})
	}
}

// An answer needs the ID of a question that is open and was shown.
func TestAnAnswerToNoOpenQuestionIsRefused(t *testing.T) {
	f := newWorkerToolsFixture(t)
	b := newAnswerBench(f.db, "coord", f.queue, f.ops)
	wantReject(t, b.answer(t, "never-asked", "yes", ""), policycode.DecisionNotFound.String())
	asked := asking(t, f, api.WorkerDecisionRequest{Question: "Which encoding?", BlockerClass: api.WorkerBlockerDecision})
	wantReject(t, b.answer(t, asked.DecisionID, " ", ""), policycode.ToolArgsInvalid.String())
	b.hidden[asked.WorkerID] = true
	wantReject(t, b.answer(t, asked.DecisionID, "yes", ""), policycode.DecisionNotShown.String())
	delete(b.hidden, asked.WorkerID)
	testutil.FailErr(t, "answer", b.answer(t, asked.DecisionID, "UTF-8", ""))
}

// A question that changed, or whose round runs, when its answer is applied
// keeps its own code.
func TestAQuestionThatMovedNamesWhy(t *testing.T) {
	for err, want := range map[error]policycode.Code{
		errDecisionMissing:     policycode.DecisionNotFound,
		errDecisionJobMismatch: policycode.DecisionNotFound,
		errDecisionChanged:     policycode.DecisionChanged,
		&DecisionStateError{JobID: "job-1", Status: "running"}: policycode.DecisionNotSuspended,
	} {
		wantReject(t, resolveRefusal("fixer", err), want.String())
	}
}

func TestResolveDecisionOption(t *testing.T) {
	opts := []string{"do A", "do B"}
	if got, ok := resolveDecisionOption("2", opts); !ok || got != "do B" {
		t.Fatalf("index: %q %v", got, ok)
	}
	if got, ok := resolveDecisionOption("DO a", opts); !ok || got != "do A" {
		t.Fatalf("text: %q %v", got, ok)
	}
	if got, ok := resolveDecisionOption("3", []string{"3", "8"}); !ok || got != "3" {
		t.Fatalf("numeric option text must win over its ordinal: %q %v", got, ok)
	}
	if _, ok := resolveDecisionOption("9", opts); ok {
		t.Fatal("out-of-range index accepted")
	}
	if _, ok := resolveDecisionOption("nope", opts); ok {
		t.Fatal("unknown text accepted")
	}
}

func TestWorkerSubjectRespectsSessionOwnership(t *testing.T) {
	q := &answerStubQueue{task: &api.WorkerTask{ID: "worker", ParentSessionID: "parent", Brief: "Repair login"}}
	for _, sessionID := range []string{"parent", "other"} {
		out := &tools.ToolInvocationOut{}
		captureWorkerSubject(tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sessionID},
			Effects:  tools.InvocationEffects{Out: out},
		}, q, "worker")
		expected := ""
		if sessionID == "parent" {
			expected = "Repair login"
		}
		if out.DisplaySubject != expected {
			t.Fatalf("%s subject = %q", sessionID, out.DisplaySubject)
		}
	}
}

// A decision answer is read back only from a row its kind declares; the same
// payload in any other row is not an answer.
func TestDecisionAnswerIsReadOnlyFromItsDeclaredRow(t *testing.T) {
	req := api.WorkerDecisionRequest{Question: "Which option?", Options: []string{"first option", "second option"}}
	for _, by := range []string{DecisionResolvedByCoordinator, DecisionResolvedByUser} {
		written, err := DecisionAnswerMessage(t.Context(), req, "first option", by)
		testutil.FailErr(t, "render the answer", err)
		for _, kind := range append(api.AllMessageKindValues(), "") {
			row := written
			row.Kind = kind
			feedback, ok := DecisionAnswerFromMessage(row)
			want := kind == api.MessageKindWorkerDecisionAnswer
			if ok != want {
				t.Errorf("resolved by %s, kind %q: read as answer %v, want %v", by, kind, ok, want)
			}
			if want && (feedback.Answer != "first option" || feedback.ResolvedBy != by) {
				t.Errorf("resolved by %s: read %q by %q", by, feedback.Answer, feedback.ResolvedBy)
			}
		}
	}
}
