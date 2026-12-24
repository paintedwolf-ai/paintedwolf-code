package runtime_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
	"github.com/lycaon/lycaon/pkg/api"
)

type review = workflowdef.PhaseContentReview

// reviewAnswers are the answers a workflow or a phase can give.
func reviewAnswers() map[string]*review {
	return map[string]*review{"nothing": nil, "none": {None: true}, "every change": {}, "docs": {Paths: []string{"docs/**"}}}
}

// reviewWorkflow has a phase that states nothing before one that answers phase.
func reviewWorkflow(id string, whole, phase *review) workflowdef.Manifest {
	return workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: id, Version: "1.0.0", Name: "Name of " + id, Controls: workflowdef.ManifestControls{ContentReview: whole},
		PhaseDefs: []workflowdef.PhaseDef{{ID: "draft", Next: "build"}, {ID: "build", ContentReview: phase, Next: "done"}, {ID: "done"}},
	})
}

func addWorkflows(mgr *workflow.RunManager, manifests ...workflowdef.Manifest) {
	all := mgr.Resolver.Overlay.All()
	for _, m := range manifests {
		all[workflowdef.ManifestKey(m.ID, m.Version)] = m
	}
	mgr.Resolver.Overlay = workflowdef.NewRegistry(all)
}

// requireReview asks for a chat and for one of its workers, before and after a
// restart of the host.
func requireReview(t *testing.T, mgr *workflow.RunManager, sessions *store.Repositories, want *review, asks string) {
	t.Helper()
	chat, err := sessions.Sessions.Get(t.Context(), "sess-1")
	testutil.FailErr(t, "read chat", err)
	worker, err := sessions.Sessions.CreateChild(t.Context(), chat, api.SpawnChildRequest{AgentType: "implementer", Prompt: "Change the sources."})
	testutil.FailErr(t, "create worker", err)
	restarted := workflow.NewManager(mgr.Store, sessions, mgr.Resolver.Overlay, nil)
	if want == nil {
		asks = ""
	}
	for host, policy := range map[string]*workflow.RunManager{"running": mgr, "restarted": restarted} {
		for who, session := range map[string]string{"chat": chat.ID, "worker": worker.ID} {
			name, got, err := policy.Policy.ContentReview(t.Context(), session)
			testutil.FailErr(t, "read review", err)
			if diff := cmp.Diff(want, got); diff != "" || name != asks {
				t.Errorf("%s host, %s: %q asks, want %q; review differs:\n%s", host, who, name, asks, diff)
			}
		}
	}
}

func TestWorkflowReviewHoldsUnlessThePhaseAnswers(t *testing.T) {
	for wholeName, whole := range reviewAnswers() {
		for phaseName, phase := range reviewAnswers() {
			t.Run(wholeName+"/"+phaseName, func(t *testing.T) {
				mgr, sessions, _, _ := testManagerWithRegistry(t)
				addWorkflows(mgr, reviewWorkflow("release", whole, phase))
				run, err := startRun(t.Context(), mgr, "sess-1", "release", "1.0.0")
				testutil.FailErr(t, "start workflow", err)
				requireReview(t, mgr, sessions, whole, "Name of release")
				run, err = mgr.Phases.Advance(t.Context(), run.ID)
				testutil.FailErr(t, "enter build", err)
				if run.CurrentPhase != "build" {
					t.Fatalf("run is in %q", run.CurrentPhase)
				}
				want := phase
				if want == nil {
					want = whole
				}
				requireReview(t, mgr, sessions, want, "Name of release")
			})
		}
	}
}

func TestCalledWorkflowKeepsItsCallersReview(t *testing.T) {
	for name, own := range reviewAnswers() {
		t.Run(name, func(t *testing.T) {
			mgr, sessions, _, _ := testManagerWithRegistry(t)
			addWorkflows(mgr, reviewWorkflow("caller", &review{Paths: []string{"src/**"}}, nil), reviewWorkflow("called", own, nil))
			run, err := startRun(t.Context(), mgr, "sess-1", "caller", "1.0.0")
			testutil.FailErr(t, "start caller", err)
			_, err = mgr.Children.InvokeChild(t.Context(), run.ID, workflowdef.InvokeWorkflowSpec{WorkflowID: "called", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone})
			testutil.FailErr(t, "call workflow", err)
			if own == nil {
				requireReview(t, mgr, sessions, &review{Paths: []string{"src/**"}}, "Name of caller")
			} else {
				requireReview(t, mgr, sessions, own, "Name of called")
			}
		})
	}
}

// The workflow the host attaches to a chat asks for no review, in any phase
// and when another workflow calls it.
func TestAttachedWorkflowAsksForNoReview(t *testing.T) {
	mgr, sessions, _, _ := testManagerWithRegistry(t)
	attached := reviewWorkflow("attached", &review{}, nil)
	attached.Attach.Policy = workflowdef.AttachPolicySessionCreate
	addWorkflows(mgr, attached, reviewWorkflow("caller", nil, nil))
	run, err := mgr.Ambient.StartAmbient(t.Context(), "sess-1", "attached", "1.0.0")
	testutil.FailErr(t, "attach workflow", err)
	requireReview(t, mgr, sessions, nil, "")
	_, err = mgr.Phases.Advance(t.Context(), run.ID)
	testutil.FailErr(t, "enter build", err)
	requireReview(t, mgr, sessions, nil, "")

	run, err = startRun(t.Context(), mgr, "sess-1", "caller", "1.0.0")
	testutil.FailErr(t, "start caller", err)
	_, err = mgr.Children.InvokeChild(t.Context(), run.ID, workflowdef.InvokeWorkflowSpec{WorkflowID: "attached", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone})
	testutil.FailErr(t, "call attached workflow", err)
	requireReview(t, mgr, sessions, nil, "")
}

var errUnread = errors.New("store cannot be read")

// failingRead fails the read whose turn it is, counted over all stores.
type failingRead struct{ left int }

func (f *failingRead) next() error {
	f.left--
	if f.left == 0 {
		return errUnread
	}
	return nil
}

type failingRuns struct {
	runstate.RunsRepository
	*failingRead
}

func (r failingRuns) ActiveBySession(ctx context.Context, id string) (*api.WorkflowRun, error) {
	if err := r.next(); err != nil {
		return nil, err
	}
	return r.RunsRepository.ActiveBySession(ctx, id)
}

func (r failingRuns) Get(ctx context.Context, id string) (*api.WorkflowRun, error) {
	if err := r.next(); err != nil {
		return nil, err
	}
	return r.RunsRepository.Get(ctx, id)
}

func (r failingRuns) RunManifest(ctx context.Context, id string) (string, error) {
	if err := r.next(); err != nil {
		return "", err
	}
	return r.RunsRepository.RunManifest(ctx, id)
}

type failingSessions struct {
	workflowruntime.Sessions
	*failingRead
}

func (s failingSessions) Get(ctx context.Context, id string) (*api.Session, error) {
	if err := s.next(); err != nil {
		return nil, err
	}
	return s.Sessions.Get(ctx, id)
}

// No read on the way from a worker to the review of a calling workflow can fail
// and leave the answer that nobody asks.
func TestUnreadWorkflowReviewIsNeverAnAnswer(t *testing.T) {
	mgr, sessions, _, _ := testManagerWithRegistry(t)
	addWorkflows(mgr, reviewWorkflow("caller", &review{}, nil), reviewWorkflow("called", nil, nil))
	run, err := startRun(t.Context(), mgr, "sess-1", "caller", "1.0.0")
	testutil.FailErr(t, "start caller", err)
	_, err = mgr.Children.InvokeChild(t.Context(), run.ID, workflowdef.InvokeWorkflowSpec{WorkflowID: "called", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone})
	testutil.FailErr(t, "call workflow", err)
	chat, err := sessions.Sessions.Get(t.Context(), "sess-1")
	testutil.FailErr(t, "read chat", err)
	worker, err := sessions.Sessions.CreateChild(t.Context(), chat, api.SpawnChildRequest{AgentType: "implementer", Prompt: "Change the sources."})
	testutil.FailErr(t, "create worker", err)

	policy, read := *mgr.Policy, &failingRead{}
	resolver := *policy.Resolver
	policy.Runs = failingRuns{policy.Runs, read}
	policy.Sessions = failingSessions{policy.Sessions, read}
	resolver.Runs = policy.Runs
	policy.Resolver = &resolver
	for failing := 1; ; failing++ {
		read.left = failing
		_, got, err := policy.ContentReview(t.Context(), worker.ID)
		if read.left > 0 {
			testutil.FailErr(t, "read review", err)
			if got == nil || failing == 1 {
				t.Fatalf("review = %+v after %d reads", got, failing-1)
			}
			return
		}
		if !errors.Is(err, errUnread) {
			t.Errorf("read %d failed and the answer was %+v, %v", failing, got, err)
		}
	}
}
