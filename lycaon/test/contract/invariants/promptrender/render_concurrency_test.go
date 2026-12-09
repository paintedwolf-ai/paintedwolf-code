package promptrender

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/casegen"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

var representativeKicks = []string{"coordinator-roots-changed", "session-agent-enabled"}

func TestRenderMachineryIsRaceFree(t *testing.T) {
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "load stock", err)
	coord, worker := representativeRenderStates(t)
	stockSkills, err := StockSkills(stock)
	contractcheck.FailErr(t, "load stock skills", err)
	tracker, err := NewConditionTracker(stock)
	contractcheck.FailErr(t, "create condition tracker", err)
	oarBundle, err := loadEffectiveOARNextStepsBundle(stock)
	contractcheck.FailErr(t, "load OAR rules", err)
	for _, rule := range oarBundle.nextStepRules {
		tracker.RegisterRule(rule)
	}
	t.Cleanup(tracker.Install())

	fixture := concurrentRenderFixture{
		stock: stock, coord: coord, worker: worker, skills: stockSkills,
		engine: stock.Engine(), cache: hoststate.NewRenderCache(),
		inputs: newRenderInputs(stock.Catalog),
	}
	for range 2 {
		runConcurrentRenderBatch(t, tracker, fixture)
	}
	hits, misses, _ := fixture.cache.Stats()
	if hits == 0 || misses == 0 {
		t.Fatalf("render cache hits=%d misses=%d, want both", hits, misses)
	}

	hold := hoststate.HoldAuthorityMemos()
	defer hold()
	auth, err := hoststate.FreezeTurnAuthority(ctx, coord)
	contractcheck.FailErr(t, "freeze coordinator authority", err)
	reg, err := anchor.LoadRegistryFromConfigRoot()
	contractcheck.FailErr(t, "load kick registry", err)
	sweep := newKickSweep(stock, reg, fixture.cache, func(v string) { t.Error(v) })
	sweep.inputs = fixture.inputs
	sweep.envelopes = canonicalKickEnvelope
	err = sweep.parallelCoordinatorKicks(ctx, tracker, reg, representativeKicks, []coordRep{{state: coord, auth: auth}})
	contractcheck.FailErr(t, "parallel coordinator kicks", err)
	if sweep.rendered != len(representativeKicks) {
		t.Fatalf("parallel coordinator kick renders = %d, want %d", sweep.rendered, len(representativeKicks))
	}
	t.Run("ordered-template-sweeps", checkTemplateSweepOrder)
	t.Run("static-reject-recording", func(t *testing.T) {
		checkStaticRejectRecording(t, stock)
	})
}

func checkStaticRejectRecording(t *testing.T, stock *Stock) {
	t.Helper()
	ctx := t.Context()
	tracker, err := NewConditionTracker(stock)
	contractcheck.FailErr(t, "create reject condition tracker", err)
	defer tracker.Install()()

	cases, err := rejectCases(ctx, nil)
	contractcheck.FailErr(t, "load static reject cases", err)
	env := &guidanceCaseEnv{cases: cases}
	sum := &CartesianSummary{setCase: tracker.SetCase}
	sum.markCase("earlier sweep")
	contractcheck.FailErr(t, "run reject sweep", env.sweep(ctx, tracker, sum))

	labels := map[string]bool{}
	for _, c := range cases {
		for _, set := range sweepSettings(c.knobs) {
			id := "guidance case " + c.recipient + ":" + c.unit + casegen.Label(c.knobs, set)
			labels[id] = true
		}
	}
	var sawTrue, sawFalse bool
	for _, condition := range tracker.Conditions() {
		for _, vector := range condition.Vectors {
			if !labels[vector.Case] {
				t.Fatalf("reject condition %s recorded for %q outside its sweep", condition.Site, vector.Case)
			}
			sawTrue = sawTrue || vector.Decision
			sawFalse = sawFalse || !vector.Decision
		}
	}
	if !sawTrue || !sawFalse {
		t.Fatalf("reject condition decisions: true=%t false=%t", sawTrue, sawFalse)
	}
}

func checkTemplateSweepOrder(t *testing.T) {
	const source = "{% if allowed and enabled %}yes{% else %}no{% endif %}"
	template, err := pongoplain.Compile(source)
	contractcheck.FailErr(t, "compile condition template", err)
	tracker := hoststate.NewCoverageTracker()
	contractcheck.FailErr(t, "register condition template", tracker.RegisterTemplate("sweep.md", source, pongoplain.Isolated))
	tracker.ObserveConditions(nil, nil)
	defer tracker.Install()()

	cases := []struct {
		label   string
		enabled bool
	}{
		{label: "first", enabled: true},
		{label: "second", enabled: false},
		{label: "third", enabled: true},
	}
	var sweeps []templateSweep
	for _, c := range cases {
		sweeps = append(sweeps, func(ctx context.Context, summary *CartesianSummary) error {
			summary.markCase(c.label)
			_, err := pongoplain.Execute(ctx, template, map[string]any{"allowed": true, "enabled": c.enabled})
			return err
		})
	}
	_, err = runTemplateSweeps(t.Context(), tracker, sweeps)
	contractcheck.FailErr(t, "run parallel template sweeps", err)
	conditions := tracker.Conditions()
	if len(conditions) != 1 {
		t.Fatalf("sweep conditions = %d, want 1", len(conditions))
	}
	type observation struct {
		decision bool
		label    string
		count    int
	}
	var got []observation
	for _, vector := range conditions[0].Vectors {
		got = append(got, observation{decision: vector.Decision, label: vector.Case, count: vector.Count})
	}
	want := []observation{{decision: true, label: "first", count: 2}, {decision: false, label: "second", count: 1}}
	if len(got) != len(want) || !slices.Contains(got, want[0]) || !slices.Contains(got, want[1]) {
		t.Fatalf("sweep observations = %+v, want %+v", got, want)
	}
}

func representativeRenderStates(t *testing.T) (hoststate.CoordinatorState, hoststate.WorkerState) {
	t.Helper()
	defer hoststate.HoldAuthorityMemos()()
	domains, err := hoststate.DefaultSeedDomains()
	contractcheck.FailErr(t, "load seed domains", err)
	stock := slices.IndexFunc(domains.Overlays, func(overlay hoststate.PackOverlay) bool { return overlay.ID == "stock" })
	coord, err := hoststate.ResolveCoordinatorSeed(domains, hoststate.CoordinatorSeed{
		OverlayIndex: stock, SessionMode: api.SessionModeAgent, Posture: api.SessionPostureBuild,
		WorkflowState: hoststate.WorkflowAmbientIdle, SurfaceID: "implement_investigate",
		RootTopology: hoststate.RootsSingleGit, Loading: hoststate.LoadingAllLoaded, WebSearch: true,
		ApprovalPosture: gate.PostureBalanced, TempState: hoststate.TempScratchOnly, MCPState: hoststate.MCPNone,
	})
	contractcheck.FailErr(t, "resolve coordinator state", err)
	worker, err := hoststate.ResolveWorkerSeed(t.Context(), domains, hoststate.WorkerSeed{
		OverlayIndex: stock, AgentID: "implementer", Posture: api.SessionPostureBuild,
		BranchView: hoststate.BranchIsolatedWorker, RootCount: 1, Loading: hoststate.WorkerLoadingAllLoaded,
		ParentSessionMode: api.SessionModeAgent, WebSearch: true,
		ApprovalPosture: gate.PostureBalanced, TempState: hoststate.TempScratchOnly,
	})
	contractcheck.FailErr(t, "resolve worker state", err)
	if coord.Excluded || worker.Excluded {
		t.Fatalf("representative states excluded: coordinator=%q worker=%q", coord.ExcludedReason, worker.ExcludedReason)
	}
	return coord, worker
}

type concurrentRenderFixture struct {
	stock  *Stock
	coord  hoststate.CoordinatorState
	worker hoststate.WorkerState
	skills []skills.Skill
	engine *prompts.FileTemplateEngine
	cache  *hoststate.RenderCache
	inputs *renderInputs
}

func runConcurrentRenderBatch(t *testing.T, tracker *hoststate.CoverageTracker, fixture concurrentRenderFixture) {
	t.Helper()
	workers := max(2, runtime.GOMAXPROCS(0))
	type result struct {
		fork *hoststate.CoverageTracker
		err  error
	}
	results := make([]result, workers)
	ready := make(chan struct{}, workers)
	start := make(chan struct{})
	var group sync.WaitGroup
	for index := range results {
		group.Go(func() {
			defer hoststate.HoldAuthorityMemos()()
			ready <- struct{}{}
			<-start
			ctx, fork := tracker.ForkTemplateRecording(t.Context())
			label := fmt.Sprintf("concurrent render %d", index)
			fork.SetCase(label)
			forkResult := &results[index]
			forkResult.fork = fork
			forkResult.err = fixture.render(ctx, index)
			if forkResult.err == nil {
				forkResult.err = checkScopedRenderObservations(fork, label)
			}
		})
	}
	for range workers {
		<-ready
	}
	close(start)
	group.Wait()

	for index, result := range results {
		contractcheck.FailErr(t, fmt.Sprintf("render worker %d", index), result.err)
		tracker.MergeTemplateRecording(result.fork)
	}
}

func checkScopedRenderObservations(fork *hoststate.CoverageTracker, label string) error {
	partitions := map[string]bool{}
	for _, cond := range fork.Conditions() {
		for _, vec := range cond.Vectors {
			if vec.Case != label {
				return fmt.Errorf("guard %s recorded for %q, want %q", cond.Site, vec.Case, label)
			}
			if vec.Recomposes {
				partitions[vec.Partition] = true
			}
		}
	}
	if !partitions["coordinator"] || !partitions["worker"] {
		return fmt.Errorf("scoped replay missed a recipient: %v", partitions)
	}
	return nil
}

func (f concurrentRenderFixture) render(ctx context.Context, index int) error {
	kick := representativeKicks[index%len(representativeKicks)]
	if !f.inputs.of(prompts.KicksTemplatePrefix + kick + ".md").ok {
		return fmt.Errorf("could not resolve inputs for %s", kick)
	}
	if _, err := agentdef.LoadEffectiveWithCatalog(f.stock.Catalog); err != nil {
		return err
	}
	if _, err := sandbox.LoadToolProfilesWithCatalog(f.stock.Catalog); err != nil {
		return err
	}
	coordAuth, err := hoststate.FreezeTurnAuthority(ctx, f.coord)
	if err != nil {
		return err
	}
	workerAuth, err := hoststate.FreezeWorkerAuthority(ctx, f.worker)
	if err != nil {
		return err
	}
	if err := f.renderRecipientPrompts(ctx, coordAuth, workerAuth); err != nil {
		return err
	}
	return f.renderRecipientGuidance(ctx, coordAuth, workerAuth)
}

func (f concurrentRenderFixture) renderRecipientPrompts(ctx context.Context, coord, worker hoststate.TurnAuthority) error {
	units, err := prompts.UnitCatalogForEngine(f.engine)
	if err != nil {
		return err
	}
	vars, err := buildCoordinatorStandingVars(f.coord, coord.Reader, f.skills, prompts.ExecutionModePromptTransition{}, false)
	if err != nil {
		return err
	}
	standing, err := renderStandingFromVars(ctx, f.engine, units, f.coord.TurnProfile, coord.Reader.Selection(), vars)
	if err != nil {
		return err
	}
	persona, err := prompts.RenderPersona(ctx, f.engine, f.worker.AgentID, worker.Reader, workerPersonaOccurrence(worker.Reader, f.skills))
	if err != nil {
		return err
	}
	if strings.TrimSpace(standing) == "" || strings.TrimSpace(persona) == "" {
		return fmt.Errorf("empty standing prompt or worker persona")
	}
	renderer := prompts.NewInjectRenderer(f.engine)
	sum := &CartesianSummary{}
	if err := renderAndCheckToolProcedures(ctx, f.stock, renderer, f.coord.ID, f.stock.Catalog.Revision, &f.coord, coord,
		f.coord.SessionMode, f.coord.Posture, nil, f.cache, sum); err != nil {
		return err
	}
	if err := f.renderOneSkill(ctx, coord.Reader); err != nil {
		return err
	}
	return f.renderOneSkill(ctx, worker.Reader)
}

func (f concurrentRenderFixture) renderOneSkill(ctx context.Context, reader prompts.Reader) error {
	for _, skill := range f.skills {
		if !toolvocab.SkillToolsOfferedForReader(skill, reader) {
			continue
		}
		vars, err := prompts.SkillVars(reader)
		if err != nil {
			return err
		}
		_, err = renderSkillCached(ctx, f.cache, f.stock.Catalog.Revision, skill, vars)
		return err
	}
	return fmt.Errorf("no skill is offered to the representative reader")
}

func (f concurrentRenderFixture) renderRecipientGuidance(ctx context.Context, coord, worker hoststate.TurnAuthority) error {
	resolver, err := newNamedWorkerResolver(ctx, f.stock)
	if err != nil {
		return err
	}
	sum := &CartesianSummary{}
	coordinator := coordRep{state: f.coord, auth: coord}
	renderer := prompts.NewInjectRenderer(f.engine)
	now := time.Date(2026, 8, 1, 14, 0, 0, 0, time.UTC)
	if err := renderRemainingCoordInjectsForRep(ctx, f.stock, renderer, coordinator, resolver.forCoordinatorState(f.coord), now, false, sum); err != nil {
		return err
	}
	if err := runWorkerInjectRenders(ctx, f.stock, []workerRep{{ws: f.worker, auth: worker}}, sum); err != nil {
		return err
	}
	env := &guidanceCaseEnv{
		inj:   renderer,
		cReps: []coordRep{coordinator},
	}
	cases, err := viewContextCases(ctx, env)
	if err != nil {
		return err
	}
	for _, fixture := range cases {
		rendered, err := fixture.render(ctx, env, map[string]int{"editors": 1})
		if err != nil {
			return err
		}
		if strings.TrimSpace(rendered.text) == "" {
			return fmt.Errorf("empty view guidance")
		}
	}
	if sum.InjectAndGuidanceCount == 0 || sum.WorkerArtifactCount == 0 {
		return fmt.Errorf("missing representative injects: coordinator=%d worker=%d", sum.InjectAndGuidanceCount, sum.WorkerArtifactCount)
	}
	return f.renderOARNextSteps(ctx, coord, worker)
}

func (f concurrentRenderFixture) renderOARNextSteps(ctx context.Context, coord, worker hoststate.TurnAuthority) error {
	harness, err := oarproducers.NewHarness(f.stock.Catalog, f.stock.Schemas, f.engine)
	if err != nil {
		return err
	}
	cells := []oarproducers.AuthCell{
		{
			Label: f.coord.ID, Role: "coordinator", SurfaceID: f.coord.TurnProfile.SurfaceID,
			ProfileID: prompts.CoordinatorProfileID, AgentType: prompts.CoordinatorProfileID,
			Mode: f.coord.SessionMode, Posture: f.coord.Posture, Auth: coord, Reach: coord.Reach,
		},
		{
			Label: f.worker.ID, Role: "worker", ProfileID: f.worker.ToolProfile, AgentType: f.worker.AgentID,
			Mode: f.worker.ParentSessionMode, Posture: f.worker.Posture, Auth: worker, Reach: worker.Reach,
		},
	}
	outcomes, err := harness.RunLifecycleHookProducers(ctx, cells)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(outcomes, func(outcome oarproducers.FiredOutcome) bool {
		return outcome.HasResolvedSteps
	}) {
		return fmt.Errorf("representative lifecycle hooks resolved no OAR next steps")
	}
	return nil
}
