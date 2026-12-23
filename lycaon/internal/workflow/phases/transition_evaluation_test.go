package phases_test

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/boolexpr"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	entryLeaf  = "var_truthy:entry_ready"
	choiceLeaf = "var_truthy:choice_ready"
)

var errInjectedRead = errors.New("injected read failure")

// leafTruth stands in for every registered condition: a leaf holds unless the
// case withholds it.
type leafTruth struct {
	unmet  map[string]bool
	failed map[string]error
	seen   []conditions.EvalContext
}

func (l *leafTruth) evaluate(ec conditions.EvalContext) (bool, error) {
	l.seen = append(l.seen, ec)
	if err := l.failed[ec.ConditionID]; err != nil {
		return false, err
	}
	return !l.unmet[ec.ConditionID], nil
}

func (l *leafTruth) registry(t *testing.T) *conditions.ConditionRegistry {
	t.Helper()
	shipped, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "read registered conditions", err)
	out := conditions.NewRegistry()
	for _, name := range shipped.ExactNames() {
		testutil.FailErr(t, "register "+name, out.Register(name, l.evaluate))
	}
	for _, prefix := range shipped.ParameterizedPrefixes() {
		testutil.FailErr(t, "register "+prefix, out.RegisterParameterized(prefix, l.evaluate))
	}
	return out
}

// faultyRuns fails chosen reads and can present an open child run.
type faultyRuns struct {
	runstate.RunsRepository
	manifestErr, varsErr, childErr error
	child                          *api.WorkflowRun
}

func (r *faultyRuns) RunManifest(ctx context.Context, id string) (string, error) {
	if r.manifestErr != nil {
		return "", r.manifestErr
	}
	return r.RunsRepository.RunManifest(ctx, id)
}

func (r *faultyRuns) GetScaffoldVars(ctx context.Context, id string) (map[string]any, error) {
	if r.varsErr != nil {
		return nil, r.varsErr
	}
	return r.RunsRepository.GetScaffoldVars(ctx, id)
}

func (r *faultyRuns) LatestChildByParentRunID(ctx context.Context, id string) (*api.WorkflowRun, error) {
	if r.childErr != nil {
		return nil, r.childErr
	}
	if r.child != nil {
		return r.child, nil
	}
	return r.RunsRepository.LatestChildByParentRunID(ctx, id)
}

// faultySessions fails the session read gates evaluate in.
type faultySessions struct {
	workflow.SessionLookup
	err error
}

func (s *faultySessions) Get(ctx context.Context, id string) (*api.Session, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.SessionLookup.Get(ctx, id)
}

type transitionHarness struct {
	mgr      *workflow.RunManager
	sessions *store.Repositories
	dir      string
	leaves   *leafTruth
	runs     *faultyRuns
	reads    *faultySessions
}

func newTransitionHarness(t *testing.T, manifest workflowdef.Manifest) *transitionHarness {
	t.Helper()
	mgr, sessions, _, dir := testManager(t)
	h := &transitionHarness{
		mgr: mgr, sessions: sessions, dir: dir, leaves: &leafTruth{},
		runs: &faultyRuns{RunsRepository: mgr.Store.Runs}, reads: &faultySessions{SessionLookup: sessions.Sessions},
	}
	registry := h.leaves.registry(t)
	mgr.SetConditionRegistry(registry)
	mgr.Phases.Gates = workflow.RegistryGateEvaluator{Registry: registry, Sessions: h.reads}
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(manifest.ID, manifest.Version): manifest,
	})
	mgr.Resolver.Runs = h.runs
	mgr.Phases.Runs = h.runs
	mgr.Phases.Sessions = h.reads
	return h
}

// transitionRoute is one way out of a phase and the caller that takes it.
type transitionRoute struct {
	manifest workflowdef.Manifest
	phase    workflowdef.PhaseDef
	edge     *workflowdef.PhaseTransitionDef
	target   string
	auto     bool
	child    bool
}

func (r transitionRoute) name() string {
	parts := []string{r.phase.ID, "default"}
	if r.edge != nil {
		parts[1] = r.edge.ID
	}
	if r.auto {
		parts = append(parts, "auto")
	}
	if r.child {
		parts = append(parts, "child")
	}
	return strings.Join(parts, "/")
}

func (r transitionRoute) entered() string {
	if r.edge == nil && r.target == workflowphases.TransitionTargetComplete {
		return ""
	}
	return r.target
}

func (r transitionRoute) request() workflowphases.TransitionRequest {
	request := workflowphases.TransitionRequest{Actor: workflowdef.TransitionActorHuman, Automatic: r.auto}
	if r.auto {
		request.Actor = workflowphases.TransitionActorHost
	}
	if r.edge != nil {
		request.EdgeID, request.Actor = r.edge.ID, r.edge.Actors[0]
	}
	return request
}

// routesOf lists every way out of every phase of a manifest.
func routesOf(manifest workflowdef.Manifest) []transitionRoute {
	var routes []transitionRoute
	for _, phase := range manifest.PhaseDefs {
		if phase.Terminal {
			continue
		}
		for _, child := range []bool{false, true} {
			run := &api.WorkflowRun{CurrentPhase: phase.ID}
			if child {
				if phase.ChildCompleteWhen == "" && phase.ChildNext == "" {
					continue
				}
				run.ParentRunID = new("parent")
			}
			target, ok := manifest.ResolveAdvanceTargetForRun(run, phase.ID)
			if !ok {
				target = workflowphases.TransitionTargetComplete
			}
			def, _ := manifest.PhaseForRun(run, phase.ID)
			route := transitionRoute{manifest: manifest, phase: def, target: target, child: child}
			routes = append(routes, route)
			if workflowdef.EffectiveAdvancePolicy(manifest, def) != api.AdvanceWhenGateMetCoordinator {
				route.auto = true
				routes = append(routes, route)
			}
		}
		for i := range phase.Transitions {
			edge := &phase.Transitions[i]
			routes = append(routes, transitionRoute{manifest: manifest, phase: phase, edge: edge, target: edge.To})
		}
	}
	return routes
}

// transitionCase is the run a route is taken from.
type transitionCase struct {
	status      api.WorkflowRunStatus
	mode        api.SessionMode
	version     string
	vars        map[string]any
	leaves      leafTruth
	childOpen   bool
	manifestErr error
	varsErr     error
	childErr    error
	sessionErr  error
}

// transitionFault breaks one thing a transition needs.
type transitionFault struct {
	name string
	// slot groups faults that cannot hold at once.
	slot    string
	reasons []workflowphases.TransitionReason
	apply   func(*transitionCase)
}

func leafReason(route transitionRoute, leaf string) workflowphases.TransitionReason {
	switch {
	case strings.HasPrefix(leaf, conditions.ObligationGatePrefix):
		return workflowphases.ReasonObligationHeld
	case leaf == "human_approval":
		return workflowphases.ReasonHumanApprovalPending
	case route.child && route.phase.ChildCompleteWhen != "":
		return workflowphases.ReasonChildGateUnmet
	default:
		return workflowphases.ReasonGateUnmet
	}
}

// expressionLeaves returns the leaves whose absence alone fails the expression.
func expressionLeaves(t *testing.T, expression string) []string {
	t.Helper()
	if strings.TrimSpace(expression) == "" {
		return nil
	}
	node, err := boolexpr.Parse(expression)
	testutil.FailErr(t, "parse "+expression, err)
	var needed []string
	for _, leaf := range boolexpr.CollectIdents(node) {
		if !boolexpr.Eval(node, func(name string) bool { return name != leaf }) {
			needed = append(needed, leaf)
		}
	}
	return needed
}

func gateLeaves(t *testing.T, phase workflowdef.PhaseDef) []string {
	t.Helper()
	when := strings.TrimSpace(phase.CompleteWhen)
	if when == vocabulary.CompleteWhenGatesSatisfied {
		return phase.Gates
	}
	if gate, ok := strings.CutPrefix(when, vocabulary.CompleteWhenGateSatisfied); ok {
		return []string{gate}
	}
	return expressionLeaves(t, when)
}

func withholdLeaf(leaf string) func(*transitionCase) {
	return func(c *transitionCase) { c.leaves.unmet[leaf] = true }
}

// faultsOf lists everything that can stop a route, with the reasons it gives.
func faultsOf(t *testing.T, route transitionRoute) []transitionFault {
	t.Helper()
	var faults []transitionFault
	add := func(name, slot string, apply func(*transitionCase), reasons ...workflowphases.TransitionReason) {
		faults = append(faults, transitionFault{name: name, slot: slot, reasons: reasons, apply: apply})
	}
	for _, status := range api.AllWorkflowRunStatusValues() {
		if status == api.WorkflowRunStatusRunning || status == api.WorkflowRunStatusPaused && route.edge == nil && !route.auto {
			continue
		}
		add("status "+string(status), "status", func(c *transitionCase) { c.status = status }, workflowphases.ReasonNotRunnable)
	}
	add("open child", "status", func(c *transitionCase) {
		c.status, c.childOpen = api.WorkflowRunStatusPausedOnChild, true
	}, workflowphases.ReasonChildRunOpen)
	add("child read", "status", func(c *transitionCase) { c.childErr = errInjectedRead }, workflowphases.ReasonEvaluationFailed)
	add("manifest missing", "manifest", func(c *transitionCase) { c.version = "0.0.0" }, workflowphases.ReasonManifestUnavailable)
	add("manifest read", "manifest", func(c *transitionCase) { c.manifestErr = errInjectedRead }, workflowphases.ReasonEvaluationFailed)
	add("variables missing", "variables", func(c *transitionCase) { c.varsErr = runstate.ErrScaffoldUnavailable }, workflowphases.ReasonScaffoldUnavailable)
	add("variables read", "variables", func(c *transitionCase) { c.varsErr = errInjectedRead }, workflowphases.ReasonEvaluationFailed)
	if entered := route.entered(); entered != "" && route.manifest.PhaseRequiresAgent(entered) {
		add("ask session", "mode", func(c *transitionCase) { c.mode = api.SessionModeAsk }, workflowphases.ReasonAskPhaseRestricted)
	}
	switch {
	case route.edge != nil:
		add("open question", "input", func(c *transitionCase) {
			c.vars["user_feedback"] = map[string]any{route.phase.ID: map[string]any{"pending": true}}
		}, workflowphases.ReasonPendingInput)
		add("session read", "leaf", func(c *transitionCase) { c.sessionErr = errInjectedRead }, workflowphases.ReasonEvaluationFailed)
		for _, leaf := range expressionLeaves(t, route.edge.When) {
			add("edge "+leaf, "leaf", withholdLeaf(leaf), workflowphases.ReasonTargetEntryUnmet)
		}
		return faults
	case !route.auto:
		add("open request", "input", func(c *transitionCase) {
			c.vars[runstate.WorkflowRequestFeedbackID] = map[string]any{"cadence": "each_turn", "status": runstate.RequestStatusPending}
		}, workflowphases.ReasonPendingInput)
	}
	if route.phase.CompleteWhen != "" || route.entered() != "" {
		add("session read", "leaf", func(c *transitionCase) { c.sessionErr = errInjectedRead }, workflowphases.ReasonEvaluationFailed)
	}
	for _, leaf := range gateLeaves(t, route.phase) {
		reasons := []workflowphases.TransitionReason{leafReason(route, leaf)}
		if route.phase.TopologyBound() {
			reasons = append(reasons, workflowphases.ReasonObligationHeld)
		}
		add("gate "+leaf, "leaf", withholdLeaf(leaf), reasons...)
		add("gate read "+leaf, "leaf", func(c *transitionCase) { c.leaves.failed[leaf] = errInjectedRead }, workflowphases.ReasonEvaluationFailed)
	}
	if route.entered() != "" {
		add("entry", "entry", withholdLeaf(entryLeaf), workflowphases.ReasonTargetEntryUnmet)
		add("entry read", "entry", func(c *transitionCase) { c.leaves.failed[entryLeaf] = errInjectedRead }, workflowphases.ReasonEvaluationFailed)
	}
	return faults
}

func (h *transitionHarness) start(t *testing.T, route transitionRoute, faults ...transitionFault) *api.WorkflowRun {
	t.Helper()
	ctx := t.Context()
	c := transitionCase{
		status: api.WorkflowRunStatusRunning, mode: api.SessionModeAgent, version: route.manifest.Version,
		vars:   map[string]any{},
		leaves: leafTruth{unmet: map[string]bool{}, failed: map[string]error{}},
	}
	// A review phase leaves only on its committed gate.
	for _, gate := range gateLeaves(t, route.phase) {
		c.vars = runstate.SetGateSatisfied(c.vars, gate, true)
	}
	for _, fault := range faults {
		fault.apply(&c)
	}
	*h.runs = faultyRuns{RunsRepository: h.mgr.Store.Runs}
	*h.leaves = c.leaves
	h.reads.err = nil
	sess, err := h.sessions.Sessions.Create(ctx, api.CreateSessionRequest{Mode: &c.mode}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	run := &api.WorkflowRun{
		ID: uuid.NewString(), SessionID: sess.ID, WorkflowID: route.manifest.ID, WorkflowVersion: c.version,
		CurrentPhase: route.phase.ID, Status: api.WorkflowRunStatusRunning,
	}
	if route.child {
		parent := &api.WorkflowRun{
			ID: uuid.NewString(), SessionID: sess.ID, WorkflowID: route.manifest.ID, WorkflowVersion: route.manifest.Version,
			CurrentPhase: route.phase.ID, Status: api.WorkflowRunStatusPausedOnChild,
		}
		testutil.FailErr(t, "create parent run", h.mgr.Store.State.CreateState(ctx, parent, h.dir, nil))
		run.ParentRunID = &parent.ID
	}
	testutil.FailErr(t, "create run", h.mgr.Store.State.CreateState(ctx, run, h.dir, c.vars))
	stored, _ := h.stored(t, run.ID)
	if c.status != stored.Status {
		stored.Status = c.status
		if c.status.IsTerminal() {
			stored.CompletedAt = new(time.Now().UTC())
		}
		if c.status == api.WorkflowRunStatusFailed {
			stored.Failure = &api.WorkflowFailure{Code: runstate.ReportNotAcceptedFailureCode, Message: "The report was not accepted."}
		}
		testutil.FailErr(t, "set run status", h.mgr.Store.State.Update(ctx, stored))
	}
	h.reads.err = c.sessionErr
	h.runs.manifestErr, h.runs.varsErr, h.runs.childErr = c.manifestErr, c.varsErr, c.childErr
	if c.childOpen {
		h.runs.child = &api.WorkflowRun{ID: uuid.NewString(), ParentRunID: &run.ID, Status: api.WorkflowRunStatusRunning}
	}
	return stored
}

func (h *transitionHarness) take(ctx context.Context, route transitionRoute, runID string) error {
	var err error
	switch {
	case route.edge != nil:
		_, err = h.mgr.Phases.FireTransition(ctx, runID, route.edge.ID, route.edge.Actors[0])
	case route.auto:
		_, err = h.mgr.Phases.TryAutoAdvance(ctx, runID)
	default:
		_, err = h.mgr.Phases.Advance(ctx, runID)
	}
	return err
}

func (h *transitionHarness) stored(t *testing.T, runID string) (*api.WorkflowRun, map[string]any) {
	t.Helper()
	run, err := h.mgr.Store.Runs.Get(t.Context(), runID)
	testutil.FailErr(t, "read stored run", err)
	vars, err := h.mgr.Store.Runs.GetScaffoldVars(t.Context(), runID)
	testutil.FailErr(t, "read stored variables", err)
	return run, vars
}

// worstReason applies the published precedence to the reasons a case gives.
func worstReason(reasons []workflowphases.TransitionReason) (workflowphases.CheckState, workflowphases.TransitionReason) {
	for _, state := range []workflowphases.CheckState{workflowphases.CheckBlocked, workflowphases.CheckUnknown, workflowphases.CheckOpen} {
		for _, reason := range workflowphases.AllTransitionReasons() {
			if reason.State() == state && slices.Contains(reasons, reason) {
				return state, reason
			}
		}
	}
	return workflowphases.CheckMet, ""
}

// shippedTransitionManifests returns the shipped catalog and the choice
// fixture, with a condition on every phase entry and choice.
func shippedTransitionManifests(t *testing.T) map[string]workflowdef.Manifest {
	t.Helper()
	registry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "load shipped workflows", err)
	out := registry.All()
	for key, manifest := range out {
		manifest.PhaseDefs = slices.Clone(manifest.PhaseDefs)
		for i := range manifest.PhaseDefs {
			manifest.PhaseDefs[i].EntryWhen = entryLeaf
			manifest.PhaseDefs[i].Transitions = slices.Clone(manifest.PhaseDefs[i].Transitions)
			for j := range manifest.PhaseDefs[i].Transitions {
				manifest.PhaseDefs[i].Transitions[j].When = choiceLeaf
			}
		}
		out[key] = workflowdef.FinalizeManifest(manifest)
	}
	return out
}

func requireEvaluation(t *testing.T, got workflowphases.TransitionEvaluation, reasons []workflowphases.TransitionReason) {
	t.Helper()
	state, reason := worstReason(reasons)
	if got.State != state || got.Reason != reason {
		t.Fatalf("evaluation = %s/%s, want %s/%s; checks %+v", got.State, got.Reason, state, reason, got.Checks)
	}
	for _, want := range reasons {
		if !slices.ContainsFunc(got.Checks, func(check workflowphases.TransitionCheck) bool {
			return check.Reason == want && check.State == want.State() && check.Subject != ""
		}) {
			t.Fatalf("no %s check in %+v", want, got.Checks)
		}
	}
}

// A run leaves its phase exactly when the evaluation says the transition is
// met, for every shipped workflow, phase and route, and for each thing that can
// stop one.
func TestTransitionsAreTakenOnlyWhenMet(t *testing.T) {
	seen := map[workflowphases.TransitionReason]bool{}
	for key, manifest := range shippedTransitionManifests(t) {
		t.Run(key, func(t *testing.T) {
			h := newTransitionHarness(t, manifest)
			for _, route := range routesOf(manifest) {
				h.requireRouteFollowsEvaluation(t, route, nil)
				for _, fault := range faultsOf(t, route) {
					h.requireRouteFollowsEvaluation(t, route, &fault)
					for _, reason := range fault.reasons {
						seen[reason] = true
					}
				}
			}
		})
	}
	for _, reason := range workflowphases.AllTransitionReasons() {
		// A named target that does not exist has no route to take.
		if !seen[reason] && reason != workflowphases.ReasonTargetNotFound {
			t.Errorf("no shipped workflow exercises %s", reason)
		}
	}
}

func (h *transitionHarness) requireRouteFollowsEvaluation(t *testing.T, route transitionRoute, fault *transitionFault) {
	t.Helper()
	name := route.name()
	var faults []transitionFault
	var reasons []workflowphases.TransitionReason
	if fault != nil {
		name += "/" + fault.name
		faults, reasons = []transitionFault{*fault}, fault.reasons
	}
	t.Run(name, func(t *testing.T) {
		run := h.start(t, route, faults...)
		before, beforeVars := h.stored(t, run.ID)
		h.leaves.seen = nil
		requireEvaluation(t, h.mgr.Phases.EvaluateTransition(t.Context(), run, route.request()), reasons)
		for _, ec := range h.leaves.seen {
			if ec.WorkflowRunID != run.ID || ec.SessionID != run.SessionID || ec.RunStatus != run.Status || ec.ProjectDir == "" {
				t.Fatalf("%s was evaluated outside the run and its session: %+v", ec.ConditionID, ec)
			}
		}
		after, afterVars := h.stored(t, run.ID)
		if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(beforeVars, afterVars) {
			t.Fatalf("evaluating changed the run: %+v -> %+v", before, after)
		}
		err := h.take(t.Context(), route, run.ID)
		after, afterVars = h.stored(t, run.ID)
		moved := after.CurrentPhase != before.CurrentPhase || after.Status != before.Status
		if route.target == route.phase.ID {
			moved = err == nil && after.Revision > before.Revision
		}
		if moved != (fault == nil) {
			t.Fatalf("moved = %v from %s to %s (%s): %v", moved, before.CurrentPhase, after.CurrentPhase, after.Status, err)
		}
		if fault == nil {
			// The entered phase may start a child run that needs its own approval.
			if err != nil && !errors.Is(err, runstate.ErrInheritedBlueprintNotApproved) {
				testutil.FailErr(t, "take a met transition", err)
			}
			return
		}
		if err == nil && !route.auto {
			t.Fatal("a refused transition must return its error")
		}
		var unmet *runstate.PhaseGateUnmetError
		gateRefused := errors.As(err, &unmet) && !slices.Contains(reasons, workflowphases.ReasonTargetEntryUnmet)
		if recorded := !reflect.DeepEqual(beforeVars, afterVars); recorded != gateRefused {
			t.Fatalf("recorded gate failure = %v, want %v", recorded, gateRefused)
		}
	})
}

// When several things stop a transition, its state and reason follow the
// published precedence whatever order they are found in.
func TestTransitionReasonFollowsPrecedence(t *testing.T) {
	for key, manifest := range shippedTransitionManifests(t) {
		t.Run(key, func(t *testing.T) {
			h := newTransitionHarness(t, manifest)
			for _, route := range routesOf(manifest) {
				faults := faultsOf(t, route)
				slots := map[string]transitionFault{}
				for _, fault := range faults {
					slots[fault.slot] = fault
				}
				kinds := slices.Sorted(maps.Keys(slots))
				for i, first := range kinds {
					for _, second := range kinds[i+1:] {
						a, b := slots[first], slots[second]
						reasons := visibleReasons(a, b)
						t.Run(route.name()+"/"+a.name+"/"+b.name, func(t *testing.T) {
							run := h.start(t, route, a, b)
							requireEvaluation(t, h.mgr.Phases.EvaluateTransition(t.Context(), run, route.request()), reasons)
						})
					}
				}
			}
		})
	}
}

// visibleReasons drops what an unreadable manifest or variables hide.
func visibleReasons(faults ...transitionFault) []workflowphases.TransitionReason {
	has := func(slot string) bool {
		return slices.ContainsFunc(faults, func(f transitionFault) bool { return f.slot == slot })
	}
	var out []workflowphases.TransitionReason
	for _, fault := range faults {
		switch fault.slot {
		case "mode":
			if has("manifest") {
				continue
			}
		case "input", "leaf", "entry":
			if has("manifest") || has("variables") {
				continue
			}
		}
		out = append(out, fault.reasons...)
	}
	return out
}

// Taking a transition evaluates it again, so an earlier met answer never moves
// a run whose evidence, variables or mode have changed since.
func TestEarlierEvaluationNeverAuthorizesTransition(t *testing.T) {
	changes := map[string]func(*testing.T, *transitionHarness, transitionRoute, *api.WorkflowRun) bool{
		"evidence": func(t *testing.T, h *transitionHarness, route transitionRoute, _ *api.WorkflowRun) bool {
			leaves := gateLeaves(t, route.phase)
			for _, leaf := range leaves {
				h.leaves.unmet[leaf] = true
			}
			return len(leaves) > 0
		},
		"variables": func(t *testing.T, h *transitionHarness, _ transitionRoute, run *api.WorkflowRun) bool {
			_, vars := h.stored(t, run.ID)
			vars[runstate.WorkflowRequestFeedbackID] = map[string]any{"cadence": "each_turn", "status": runstate.RequestStatusPending}
			testutil.FailErr(t, "open a request", h.mgr.Store.State.UpdateVars(t.Context(), run, h.dir, vars))
			return true
		},
		"mode": func(t *testing.T, h *transitionHarness, route transitionRoute, run *api.WorkflowRun) bool {
			if route.entered() == "" || !route.manifest.PhaseRequiresAgent(route.entered()) {
				return false
			}
			_, err := h.sessions.Sessions.SetMode(t.Context(), run.SessionID, api.SessionModeAsk)
			testutil.FailErr(t, "switch to Ask", err)
			return true
		},
	}
	applied := map[string]bool{}
	for key, manifest := range shippedTransitionManifests(t) {
		t.Run(key, func(t *testing.T) {
			h := newTransitionHarness(t, manifest)
			for _, route := range routesOf(manifest) {
				if route.edge != nil || route.auto {
					continue
				}
				for name, change := range changes {
					run := h.start(t, route)
					earlier := h.mgr.Phases.EvaluateTransition(t.Context(), run, route.request())
					if !earlier.Met() {
						t.Fatalf("%s is %s/%s before the change", route.name(), earlier.State, earlier.Reason)
					}
					if !change(t, h, route, run) {
						continue
					}
					applied[name] = true
					now, _ := h.stored(t, run.ID)
					later := h.mgr.Phases.EvaluateTransition(t.Context(), now, route.request())
					if later.Met() || reflect.DeepEqual(earlier.Basis, later.Basis) && reflect.DeepEqual(earlier.Checks, later.Checks) {
						t.Errorf("%s: evaluation did not follow the %s change", route.name(), name)
					}
					if err := h.take(t.Context(), route, run.ID); err == nil {
						t.Errorf("%s moved on an answer from before its %s changed", route.name(), name)
					}
				}
			}
		})
	}
	for name := range changes {
		if !applied[name] {
			t.Errorf("no shipped workflow exercises a %s change", name)
		}
	}
}

// Naming a target answers for that target alone, as its best route does, and only a real next step
// completes the run. An edge is no route for an actor it never admits, except
// that a person's edge waits for that person.
func TestTransitionTargets(t *testing.T) {
	for key, manifest := range shippedTransitionManifests(t) {
		t.Run(key, func(t *testing.T) {
			h := newTransitionHarness(t, manifest)
			for _, phase := range manifest.PhaseDefs {
				for _, status := range []api.WorkflowRunStatus{api.WorkflowRunStatusRunning, api.WorkflowRunStatusPaused} {
					run := h.start(t, transitionRoute{manifest: manifest, phase: phase},
						transitionFault{apply: func(c *transitionCase) { c.status = status }})
					for _, actor := range []string{workflowdef.TransitionActorHuman, workflowdef.TransitionActorCoordinator} {
						h.requireTargets(t, run, manifest, phase, actor)
					}
				}
			}
		})
	}
}

func (h *transitionHarness) requireTargets(t *testing.T, run *api.WorkflowRun, manifest workflowdef.Manifest, phase workflowdef.PhaseDef, actor string) {
	t.Helper()
	reachable, taken := map[string]bool{}, map[string]bool{}
	for _, route := range routesOf(manifest) {
		if route.phase.ID != phase.ID || route.child {
			continue
		}
		if route.edge == nil || slices.Contains(route.edge.Actors, actor) || slices.Contains(route.edge.Actors, workflowdef.TransitionActorHuman) {
			reachable[route.target] = true
		}
		request := workflowphases.TransitionRequest{Actor: actor}
		if route.edge != nil {
			request.EdgeID = route.edge.ID
		}
		taken[route.target] = taken[route.target] || h.mgr.Phases.EvaluateTransition(t.Context(), run, request).Met()
	}
	targets := []string{workflowphases.TransitionTargetComplete, "no-such-phase"}
	for _, other := range manifest.PhaseDefs {
		targets = append(targets, other.ID)
	}
	for _, target := range targets {
		got := h.mgr.Phases.EvaluateTransition(t.Context(), run, workflowphases.TransitionRequest{Target: target, Actor: actor})
		if found := got.Reason != workflowphases.ReasonTargetNotFound; found != reachable[target] {
			t.Errorf("%s: %s -> %s: %s/%s, reachable %v", actor, phase.ID, target, got.State, got.Reason, reachable[target])
		}
		if got.Met() != taken[target] {
			t.Errorf("%s run, %s: %s -> %s: %s/%s, but taking a route there is %v", run.Status, actor, phase.ID, target, got.State, got.Reason, taken[target])
		}
		if got.Basis.Target != target {
			t.Errorf("%s: %s -> %s answered for %q", actor, phase.ID, target, got.Basis.Target)
		}
	}
	next := h.mgr.Phases.EvaluateTransition(t.Context(), run, workflowphases.TransitionRequest{Actor: actor})
	if missing := next.Reason == workflowphases.ReasonTargetNotFound; missing != phase.Terminal {
		t.Errorf("%s: default next of %s: %s/%s, terminal %v", actor, phase.ID, next.State, next.Reason, phase.Terminal)
	}
}
