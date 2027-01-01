package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/decisions/decisionstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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

type answerStubResolver struct {
	sessionID string
	appended  []api.Message
}

func (r *answerStubResolver) Resolve(_ context.Context, decision api.WorkerDecisionRequest, msg api.Message) error {
	r.sessionID = decision.ChildSessionID
	r.appended = append(r.appended, msg)
	return nil
}

// shownOnce lets each job's question be answered once, as a request that
// showed it would; hidden jobs were never shown.
type shownOnce struct {
	taken  map[string]bool
	hidden map[string]bool
}

func (s *shownOnce) Take(_, jobID string, _ api.WorkerDecisionRequest) bool {
	if s.hidden[jobID] || s.taken[jobID] {
		return false
	}
	s.taken[jobID] = true
	return true
}

func answerDecisionService(t *testing.T, q *answerStubQueue, decisions sessiondecisions.Store) (*AnswerDecisionService, *answerStubResolver) {
	t.Helper()
	resolver := &answerStubResolver{}
	return &AnswerDecisionService{
		Queue:     q,
		Tasks:     q,
		Decisions: decisions,
		Resolver:  resolver,
		Shown:     &shownOnce{taken: map[string]bool{}, hidden: map[string]bool{}},
	}, resolver
}

// An answer to a question its request never showed, or a second answer to
// one it did, is refused before the worker is touched.
func TestAnswerDecisionNeedsAShownQuestion(t *testing.T) {
	q := &answerStubQueue{task: &api.WorkerTask{ID: "job-1", ParentSessionID: "parent-1", ChildSessionID: "child-1"}}
	decisions := decisionstest.New(t, decisionstest.Job{ID: "job-1", Child: "child-1"})
	if _, putErr := decisions.Put(context.Background(), api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: "job-1", Question: "q", BlockerClass: api.WorkerBlockerDecision,
	}); putErr != nil {
		testutil.FailErr(t, "store decision", putErr)
	}
	svc, resolver := answerDecisionService(t, q, decisions)
	svc.Shown.(*shownOnce).hidden["job-1"] = true
	_, err := svc.AnswerJob(context.Background(), "parent-1", "fixer", "job-1", "yes", "")
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.DecisionNotShown || len(resolver.appended) != 0 {
		t.Fatalf("unshown answer = %v appended = %d", err, len(resolver.appended))
	}
	delete(svc.Shown.(*shownOnce).hidden, "job-1")
	svc.Shown.(*shownOnce).taken["job-1"] = true
	if _, err := svc.AnswerJob(context.Background(), "parent-1", "fixer", "job-1", "yes", ""); !errors.As(err, &reject) || reject.Code != policycode.DecisionNotShown {
		t.Fatalf("second answer = %v", err)
	}
}

func TestAnswerDecisionResumesWorker(t *testing.T) {
	q := &answerStubQueue{task: &api.WorkerTask{
		ID: "job-1", ParentSessionID: "parent-1", ChildSessionID: "child-1",
		AgentType: "implementer", ProjectID: testdbseed.DefaultProjectID,
		Prompt: "Refactor the project", Brief: "Refactor the project",
	}}
	decisions := decisionstest.New(t, decisionstest.Job{ID: "job-1", Child: "child-1"})
	if _, putErr := decisions.Put(context.Background(), api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: "job-1", Question: "Refactor or work around?", Options: []string{"do A", "do B"}, BlockerClass: api.WorkerBlockerDecision,
	}); putErr != nil {
		testutil.FailErr(t, "store decision", putErr)
	}
	svc, resolver := answerDecisionService(t, q, decisions)
	out, err := svc.AnswerJob(context.Background(), "parent-1", "fixer", "job-1", "2", "")
	testutil.FailErr(t, "answer", err)
	if out.Option != "do B" || resolver.sessionID != "child-1" || len(resolver.appended) != 1 || resolver.appended[0].WorkflowFeedback == nil || resolver.appended[0].WorkflowFeedback.Answer != "do B" {
		t.Fatalf("answer = %+v appended = %+v", out, resolver.appended)
	}
	if _, err := svc.AnswerJob(context.Background(), "other", "fixer", "job-1", "do A", ""); err == nil {
		t.Fatal("answered a job from another session")
	}
}

// A decision that offers options takes one by text or number, or any other
// answer as written; one that names another job is no pending decision of
// that worker.
func TestAnswerDecisionValidation(t *testing.T) {
	q := &answerStubQueue{task: &api.WorkerTask{ID: "job-1", ParentSessionID: "parent-1", ChildSessionID: "child-1"}}
	mismatched := decisionstest.New(t, decisionstest.Job{ID: "job-other", Child: "child-1"})
	if _, putErr := mismatched.Put(context.Background(), api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: "job-other", Question: "q", Options: []string{"a", "b"}, BlockerClass: api.WorkerBlockerDecision,
	}); putErr != nil {
		testutil.FailErr(t, "store decision", putErr)
	}
	svc, _ := answerDecisionService(t, q, mismatched)
	_, err := svc.AnswerJob(context.Background(), "parent-1", "fixer", "job-1", "a", "")
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.DecisionNotFound || reject.Data["worker"] != "fixer" {
		t.Fatalf("mismatched decision: %v", err)
	}
	decisions := decisionstest.New(t, decisionstest.Job{ID: "job-1", Child: "child-1"})
	if _, putErr := decisions.Put(context.Background(), api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: "job-1", Question: "q", Options: []string{"a", "b"}, BlockerClass: api.WorkerBlockerDecision,
	}); putErr != nil {
		testutil.FailErr(t, "store matching decision", putErr)
	}
	svc, _ = answerDecisionService(t, q, decisions)
	out, err := svc.AnswerJob(context.Background(), "parent-1", "fixer", "job-1", "neither: keep both paths", "")
	testutil.FailErr(t, "free-text answer", err)
	if out.Option != "neither: keep both paths" {
		t.Fatalf("free-text answer = %+v", out)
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

func TestAnswerDecisionMissingJobRetainsTypedDecisionFacts(t *testing.T) {
	svc, _ := answerDecisionService(t, &answerStubQueue{}, decisionstest.New(t))
	_, err := svc.AnswerJob(t.Context(), "parent", "fixer", "missing", "a", "coordinator")
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.DecisionNotFound || reject.Data["worker"] != "fixer" {
		t.Fatalf("lost decision refusal: %#v / %v", reject, err)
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

// An open question has no options, so the coordinator's words are the answer,
// including one that looks like an option number.
func TestAnswerDecisionOpenQuestionTakesFreeText(t *testing.T) {
	q := &answerStubQueue{task: &api.WorkerTask{ID: "job-1", ParentSessionID: "parent-1", ChildSessionID: "child-1"}}
	decisions := decisionstest.New(t, decisionstest.Job{ID: "job-1", Child: "child-1"})
	if _, putErr := decisions.Put(context.Background(), api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: "job-1", Question: "Which encoding does the caller expect?", BlockerClass: api.WorkerBlockerDecision,
	}); putErr != nil {
		testutil.FailErr(t, "store decision", putErr)
	}
	svc, resolver := answerDecisionService(t, q, decisions)
	out, err := svc.AnswerJob(context.Background(), "parent-1", "fixer", "job-1", "2", "")
	testutil.FailErr(t, "answer", err)
	if out.Option != "2" || len(resolver.appended) != 1 || !answeredWith(resolver.appended[0], "2", api.FeedbackResponseText, DecisionResolvedByCoordinator) {
		t.Fatalf("answer = %+v appended = %+v", out, resolver.appended)
	}
}

type failingResolver struct{ err error }

func (r failingResolver) Resolve(context.Context, api.WorkerDecisionRequest, api.Message) error {
	return r.err
}

// A resolution that finds the decision gone, moved or not suspended refuses
// with that typed code, as does an answer that names no job.
func TestAnswerDecisionResolutionFailuresRaiseTheirCode(t *testing.T) {
	notSuspended := &DecisionStateError{JobID: "job-1", Status: "running"}
	for err, want := range map[error]policycode.Code{
		errDecisionMissing:     policycode.DecisionNotFound,
		errDecisionJobMismatch: policycode.DecisionNotFound,
		errDecisionChanged:     policycode.DecisionChanged,
		notSuspended:           policycode.DecisionNotSuspended,
	} {
		q := &answerStubQueue{task: &api.WorkerTask{ID: "job-1", ParentSessionID: "parent-1", ChildSessionID: "child-1"}}
		decisions := decisionstest.New(t, decisionstest.Job{ID: "job-1", Child: "child-1"})
		_, putErr := decisions.Put(context.Background(), api.WorkerDecisionRequest{
			ChildSessionID: "child-1", WorkerID: "job-1", Question: "q", BlockerClass: api.WorkerBlockerDecision,
		})
		testutil.FailErr(t, "store decision", putErr)
		svc, _ := answerDecisionService(t, q, decisions)
		svc.Resolver = failingResolver{err: err}
		_, got := svc.AnswerJob(t.Context(), "parent-1", "fixer", "job-1", "yes", "")
		if reject := toolrejection.AsToolReject(got); reject == nil || reject.Code != want {
			t.Fatalf("resolution failure %v = %v, want %s", err, got, want)
		}
		if _, got := svc.AnswerJob(t.Context(), "parent-1", "fixer", " ", "yes", ""); toolrejection.AsToolReject(got) == nil || toolrejection.AsToolReject(got).Code != policycode.DecisionNotFound {
			t.Fatalf("answer without a job = %v, want %s", got, policycode.DecisionNotFound)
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

// answeredWith reports whether a resume row is a typed decision answer.
func answeredWith(message api.Message, answer string, responseType api.FeedbackResponseType, resolvedBy string) bool {
	feedback, ok := DecisionAnswerFromMessage(message)
	return ok && feedback.Answer == answer && feedback.ResponseType == responseType && feedback.ResolvedBy == resolvedBy
}
