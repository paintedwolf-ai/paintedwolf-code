package assembly

import (
	"context"
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/testutil/exposure"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/prompttest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

type advancingTurnFrameSource struct {
	phase    string
	revision int64
}

func (s *advancingTurnFrameSource) BuildCoordinatorTurnFrame(_ context.Context, _ string, _ *api.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{
		WorkflowRevision: s.revision,
		RunContext: api.CoordinatorRunContext{
			WorkflowID: "atomic", WorkflowVersion: "1", RunID: "run-1",
			RunStatus: "running", CurrentPhase: s.phase,
		},
		Runtime: inject.WorkflowRuntimeSnapshot{
			Phases: []inject.WorkflowPhaseRow{
				{ID: "boot", Next: "work"},
				{ID: "work", CompleteWhen: "done", Terminal: true},
			},
			PhaseExit: &inject.PhaseExitView{Kind: s.phase + "-exit"},
		},
	}, nil
}

type advancingBoard struct{}

func (advancingBoard) PrependBoardIfChanged(_ context.Context, _ *api.Session, _ prompts.Reader, run api.CoordinatorRunContext) (string, bool) {
	return "board phase=" + run.CurrentPhase, true
}
func (advancingBoard) WorkerBoard(context.Context, *api.Session, prompts.Reader) (string, bool) {
	return "", false
}
func (advancingBoard) BoardInjectHash(string) string { return "board-v1" }
func (advancingBoard) InvalidateOrientation(string)  {}

type advancingOrientRecorder struct{ source *advancingTurnFrameSource }

func (r advancingOrientRecorder) RecordBoardOrientReady(context.Context, string, string) error {
	r.source.phase = "work"
	r.source.revision++
	return nil
}

// TestDynamicInjectsFollowHistory keeps dynamic injects after history.
func TestDynamicInjectsFollowHistory(t *testing.T) {
	eng := prefixStabilityEngine(t)
	sess := &api.Session{
		ID:            "tail-injects",
		Posture:       api.SessionPostureBuild,
		AgentType:     orchestration.ProfileCoordinator,
		WorkspacePath: t.TempDir(),
	}
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "first user turn"},
		{Role: api.MessageRoleAssistant, Content: "assistant reply"},
		{Role: api.MessageRoleUser, Content: "second user turn"},
	}

	eng.BeginPromptTurn(sess.ID, "")
	msgs, err := eng.BuildCompletionMessages(context.Background(), sess, history, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages: %v", err)
	}

	lastHistoryIdx := -1
	for i, m := range msgs {
		if m.Content == "second user turn" {
			lastHistoryIdx = i
		}
	}
	if lastHistoryIdx < 0 {
		t.Fatal("history tail not found in assembled messages")
	}

	for i, m := range msgs[:lastHistoryIdx] {
		if isVolatilePromptBlock(m.Content) {
			t.Fatalf("dynamic inject at index %d precedes history tail at %d:\n%s", i, lastHistoryIdx, m.Content[:120])
		}
		exposure.Absent(t, m.Content, inject.ActiveWorkflowInjectSentinel)
	}

	foundVolatileAfter := false
	for _, m := range msgs[lastHistoryIdx+1:] {
		if isVolatilePromptBlock(m.Content) {
			foundVolatileAfter = true
		}
	}
	if !foundVolatileAfter {
		t.Fatal("expected workflow runtime inject after history for an active-workflow session")
	}

	if breakIdx := promptCacheMarkedIndex(msgs); breakIdx != lastHistoryIdx {
		t.Fatalf("PromptCacheBreakpoint at %d, want last history message at %d", breakIdx, lastHistoryIdx)
	}
}

func TestBoardOrientationRefreshesAtomicTurnFrameBeforeRender(t *testing.T) {
	root := kickTestRoot(t)
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	source := &advancingTurnFrameSource{phase: "boot", revision: 1}
	eng := &AssemblyEngine{}
	eng.SetDeps(withListedTurnReader(AssemblyDeps{
		Prompts: pe, Injects: prompts.NewInjectRenderer(pe),
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		CoordinatorFrame: source,
		Board:            advancingBoard{},
		BoardOrientReady: advancingOrientRecorder{source: source},
	}, prompttest.CoordinatorTools))
	sess := &api.Session{ID: "atomic-frame", AgentType: orchestration.ProfileCoordinator, WorkspacePath: t.TempDir()}
	eng.BeginPromptTurn(sess.ID, "")
	msgs, err := eng.BuildCompletionMessages(context.Background(), sess, nil, nil)
	testutil.FailErr(t, "build completion messages", err)
	joined := ""
	for _, msg := range msgs {
		joined += msg.Content + "\n"
	}
	if strings.Contains(joined, "phase 1/2 — boot") || strings.Contains(joined, "board phase=boot") {
		t.Fatalf("prompt retained stale boot revision:\n%s", joined)
	}
	if !strings.Contains(joined, "phase 2/2 — work") || !strings.Contains(joined, "board phase=work") {
		t.Fatalf("prompt missing refreshed work revision:\n%s", joined)
	}
}

type childStartTurnFrameSource struct {
	runID, phase string
}

func (s *childStartTurnFrameSource) BuildCoordinatorTurnFrame(_ context.Context, _ string, _ *api.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{
		WorkflowID: "atomic", WorkflowVersion: "1", RunID: s.runID,
		RunStatus: "running", CurrentPhase: s.phase,
	}}, nil
}

// childStartOrientRecorder starts a child run while the parent's inject is recorded.
type childStartOrientRecorder struct {
	source   *childStartTurnFrameSource
	recorded []string
}

func (r *childStartOrientRecorder) RecordBoardOrientReady(context.Context, string, string) error {
	r.recorded = append(r.recorded, r.source.runID+"/"+r.source.phase)
	switch r.source.runID {
	case "parent":
		r.source.runID, r.source.phase = "child", "boot"
	case "child":
		r.source.phase = "work"
	}
	return nil
}

func TestBoardOrientationRecordsInjectForRefreshedRun(t *testing.T) {
	root := kickTestRoot(t)
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	source := &childStartTurnFrameSource{runID: "parent", phase: "execute"}
	recorder := &childStartOrientRecorder{source: source}
	eng := &AssemblyEngine{}
	eng.SetDeps(withListedTurnReader(AssemblyDeps{
		Prompts: pe, Injects: prompts.NewInjectRenderer(pe),
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		CoordinatorFrame: source,
		Board:            advancingBoard{},
		BoardOrientReady: recorder,
	}, prompttest.CoordinatorTools))
	sess := &api.Session{ID: "child-start-frame", AgentType: orchestration.ProfileCoordinator, WorkspacePath: t.TempDir()}
	eng.BeginPromptTurn(sess.ID, "")
	msgs, err := eng.BuildCompletionMessages(context.Background(), sess, nil, nil)
	testutil.FailErr(t, "build completion messages", err)
	if len(recorder.recorded) < 2 || recorder.recorded[1] != "child/boot" {
		t.Fatalf("recorded orientations = %v, want the child boot inject recorded", recorder.recorded)
	}
	joined := ""
	for _, msg := range msgs {
		joined += msg.Content + "\n"
	}
	if !strings.Contains(joined, "board phase=work") {
		t.Fatalf("prompt missing board for the advanced child phase:\n%s", joined)
	}
}

func TestWorkerPackBoardFollowsHistory(t *testing.T) {
	root := kickTestRoot(t)
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	inj := prompts.NewInjectRenderer(pe)
	boardEng := NewBoardEngine(placementStubBoardBuilder{hash: "worker-board"}, nil, nil)
	boardEng.SetInjectRenderer(inj)
	eng := &AssemblyEngine{}
	eng.SetDeps(withTestTurnReader(AssemblyDeps{
		Prompts: pe,
		Injects: inj,
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		Board: boardEng,
	}))
	sess := &api.Session{
		ID: "worker-board-tail", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
		Posture: api.SessionPostureBuild, AgentType: "implementer", WorkspacePath: t.TempDir(),
	}
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "first user turn"},
		{Role: api.MessageRoleAssistant, Content: "assistant reply"},
		{Role: api.MessageRoleUser, Content: "second user turn"},
	}
	eng.BeginPromptTurn(sess.ID, "")
	msgs, err := eng.BuildCompletionMessages(context.Background(), sess, history, nil)
	testutil.FailErr(t, "build completion messages", err)

	lastHistoryIdx := -1
	boardIdx := -1
	for i, m := range msgs {
		if m.Content == "second user turn" {
			lastHistoryIdx = i
		}
		if strings.Contains(m.Content, packboard.PackBoardSentinel) ||
			strings.Contains(m.Content, inject.BoardOrientationInjectSentinel) {
			if boardIdx < 0 {
				boardIdx = i
			}
		}
	}
	if lastHistoryIdx < 0 {
		t.Fatal("history tail not found in assembled messages")
	}
	if boardIdx < 0 {
		t.Fatal("expected worker pack board in assembled messages")
	}
	if boardIdx <= lastHistoryIdx {
		t.Fatalf("worker pack board at %d must follow history tail at %d", boardIdx, lastHistoryIdx)
	}
	if breakIdx := promptCacheMarkedIndex(msgs); breakIdx != lastHistoryIdx {
		t.Fatalf("PromptCacheBreakpoint at %d, want last history message at %d", breakIdx, lastHistoryIdx)
	}
}

func TestReportContractSurvivesRepeatedRequestsAndHistoryReplacement(t *testing.T) {
	eng := prefixStabilityEngine(t)
	sess := &api.Session{ID: "report-context", AgentType: orchestration.ProfileCoordinator, WorkspacePath: t.TempDir()}
	frame := inject.CoordinatorTurnFrame{
		RunContext: api.CoordinatorRunContext{WorkflowID: "security-survey", RunID: "run-1", CurrentPhase: "report"},
		Runtime: inject.WorkflowRuntimeSnapshot{
			ReportDocumentEnabled: true,
			ReportRating:          &inject.ReportRatingView{Dimensions: []string{"reachable"}, Questions: "Does untrusted input reach the flawed code?"},
			Phases:                []inject.WorkflowPhaseRow{{ID: "report"}},
		},
	}
	eng.BeginPromptTurn(sess.ID)
	for i, history := range [][]api.Message{
		{{Role: api.MessageRoleUser, Content: "review"}},
		{{Role: api.MessageRoleUser, Content: "review"}, {Role: api.MessageRoleTool, Content: "progress settled"}},
		{{Role: api.MessageRoleSystem, Content: "compacted history"}},
	} {
		eng.Cache().LoadTurn(sess.ID).Iteration = i
		msgs, err := eng.BuildCompletionMessages(t.Context(), sess, history, &frame)
		testutil.FailErr(t, "assemble report request", err)
		if n := countCoordinatorRunContextBlocks(msgs); n != 1 {
			t.Fatalf("request %d has %d workflow blocks", i, n)
		}
		found := false
		for _, msg := range msgs {
			if strings.Contains(msg.Content, inject.ActiveWorkflowInjectSentinel) {
				found = strings.Contains(msg.Content, "### Report document") && strings.Contains(msg.Content, `"disposition"`) &&
					strings.Contains(msg.Content, "Does untrusted input reach the flawed code?")
			}
		}
		if !found {
			t.Fatalf("request %d lost its report contract", i)
		}
	}
}

func projectedToolLister(profiles []sandbox.ToolProfile, schemas *toolschema.Config) toolLister {
	return func(_ context.Context, _ *api.Session, profileID string) ([]tools.ToolMeta, error) {
		at := slices.IndexFunc(profiles, func(p sandbox.ToolProfile) bool { return p.ID == profileID })
		if at < 0 {
			return nil, nil
		}
		var out []tools.ToolMeta
		for _, name := range slices.Sorted(maps.Keys(schemas.Tools)) {
			declared, ok := schemas.ToolMeta(name)
			if !ok || !profiles[at].ToolAllowed(name) {
				continue
			}
			out = append(out, tools.ToolMeta{
				Name:               name,
				Description:        declared.Description,
				DescriptionEffects: declared.DescriptionEffects,
				Tags:               declared.Tags,
				ArgsSchema:         toolschema.ProjectArgsSchema(declared.ArgsSchema),
				Deferred:           profiles[at].ToolDeferred(name),
			})
		}
		return out, nil
	}
}

func projectCommandJobsTarget(
	t *testing.T,
	sess *api.Session,
	history []api.Message,
	promptLister toolLister,
	implState func(context.Context, *api.Session) surface.ImplementSessionState,
	webSearch bool,
	rootCount int,
) []string {
	t.Helper()
	pDeps := promptloop.ContextDeps{
		Policy: toolpolicy.NewEngine(toolpolicy.EngineDeps{
			ToolLister:       fixtureToolLister{sess: sess, list: promptLister},
			ProjectRootCount: func(context.Context, *api.Session) (int, error) { return rootCount, nil },
		}),
		ImplementSessionState: implState,
		ProjectRootCount:      func(context.Context, *api.Session) (int, error) { return rootCount, nil },
		LiveResources: func(context.Context, string) toolcontract.ResourcePresence {
			return toolcontract.ResourcePresence{CommandJobs: true}
		},
		ContextSurfaceDeps: promptloop.ContextSurfaceDeps{
			WebSearchEnabled: func() bool { return webSearch },
		},
	}
	turn, err := promptloop.ProjectTurnTools(t.Context(), pDeps, sess, history, inject.CoordinatorTurnFrame{})
	testutil.FailErr(t, "ProjectTurnTools", err)

	targetOffered := make([]string, 0, len(turn.Metas))
	for _, meta := range turn.Metas {
		targetOffered = append(targetOffered, meta.Name)
	}
	sort.Strings(targetOffered)
	return targetOffered
}

type commandJobsAxisCase struct {
	name        string
	webSearch   bool
	zeroRoots   bool
	workersInFl int
	noLister    bool
}

func TestCommandJobsInjectMatchesProjectedTurnRequestAcrossAxes(t *testing.T) {
	root := kickTestRoot(t)
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "CatalogForConsumers", err)
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	testutil.FailErr(t, "LoadEffectiveToolSchemas", err)

	nonGitDir := t.TempDir()
	liveJobs := []bgprocess.JobSnapshot{{
		Handle:     "job-live-1",
		Mode:       bgprocess.JobModeBackground,
		OriginTool: "command",
		StartedAt:  time.Now().UTC().Add(-5 * time.Second),
	}}

	for _, tc := range []commandJobsAxisCase{
		{name: "one root", webSearch: true},
		{name: "no root", webSearch: true, zeroRoots: true},
		{name: "workers in flight", workersInFl: 1},
		{name: "no tools listed", webSearch: true, noLister: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runCommandJobsAxisCase(t, pe, profiles, schemas, nonGitDir, liveJobs, tc)
		})
	}
}

func runCommandJobsAxisCase(
	t *testing.T,
	pe *prompts.FileTemplateEngine,
	profiles []sandbox.ToolProfile,
	schemas *toolschema.Config,
	nonGitDir string,
	liveJobs []bgprocess.JobSnapshot,
	tc commandJobsAxisCase,
) {
	t.Helper()
	promptLister := projectedToolLister(profiles, schemas)
	if tc.noLister {
		// A host that lists no tools projects requests without them.
		promptLister = func(context.Context, *api.Session, string) ([]tools.ToolMeta, error) { return nil, nil }
	}

	implState := func(context.Context, *api.Session) surface.ImplementSessionState {
		if tc.workersInFl > 0 {
			return surface.ImplementSessionState{WorkersInFlight: tc.workersInFl, BatchPhase: "running"}
		}
		return surface.ImplementSessionState{}
	}
	history := []api.Message{{Role: api.MessageRoleUser, Content: "inspect"}}
	if tc.workersInFl > 0 {
		history = []api.Message{
			{Role: api.MessageRoleUser, Content: "implement"},
			{Role: api.MessageRoleUser, Kind: api.MessageKindHostLoopWake, Content: surface.HostLoopWakeSentinel},
		}
	}

	rootCount, wsPath := 1, nonGitDir
	rootsFn := func(context.Context, *api.Session) ([]map[string]any, int, string, int) {
		return []map[string]any{{"id": "r1", "label": "root", "path": nonGitDir, "is_primary": true, "is_active": true}}, 1, nonGitDir, 0
	}
	if tc.zeroRoots {
		rootCount, wsPath = 0, ""
		rootsFn = func(context.Context, *api.Session) ([]map[string]any, int, string, int) {
			return nil, 0, "", 0
		}
	}

	eng := &AssemblyEngine{}
	eng.SetDeps(withListedTurnReader(AssemblyDeps{
		Prompts: pe,
		Injects: prompts.NewInjectRenderer(pe),
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		ImplementSessionState: implState,
		WebSearchEnabled:      func() bool { return tc.webSearch },
		CommandJobs:           func(string) []bgprocess.JobSnapshot { return liveJobs },
		WorkspaceRoots:        rootsFn,
		SessionView: func(context.Context, *api.Session) *catalogview.View {
			return (&catalogview.View{ToolSchemas: schemas}).WithToolProfiles(profiles)
		},
	}, promptLister))

	sess := &api.Session{
		ID:            "cmd-jobs-" + strings.ReplaceAll(tc.name, " ", "-"),
		Mode:          api.SessionModeAgent,
		Posture:       api.SessionPostureBuild,
		AgentType:     orchestration.ProfileCoordinator,
		WorkspacePath: wsPath,
	}

	targetOffered := projectCommandJobsTarget(t, sess, history, promptLister, implState, tc.webSearch, rootCount)
	gotReader, err := testPromptSurface(eng).recipientReader(t.Context(), sess, true, inject.CoordinatorTurnFrame{}, history, nil)
	testutil.FailErr(t, "read the recipient", err)
	if !slices.Equal(gotReader.Offered(), targetOffered) {
		t.Fatalf("ledger reader offered = %v, want target request %v", gotReader.Offered(), targetOffered)
	}
	if gotReader.Facts()["token_session_owned_process_control"] != gotReader.CanReachProgram("kill") {
		t.Fatalf("job control differs from the executable programs on %v", targetOffered)
	}
	if gotReader.Facts()["has_git"] != false || gotReader.WebSearch() != tc.webSearch {
		t.Fatalf("reader host facts mismatch: has_git=%v web_search=%v", gotReader.Facts()["has_git"], gotReader.WebSearch())
	}
	eng.BeginPromptTurn(sess.ID, "")
	msgs, err := eng.BuildCompletionMessages(t.Context(), sess, history, nil)
	testutil.FailErr(t, "BuildCompletionMessages", err)
	var ledger string
	for _, m := range msgs {
		if strings.Contains(m.Content, "handle=job-live-1") {
			ledger = m.Content
		}
	}
	if ledger == "" {
		t.Fatal("the request lost the live job")
	}
	if strings.Contains(ledger, "`kill ") != gotReader.CanReachProgram("kill") {
		t.Fatalf("the ledger offers to stop a job and the reader can=%t:\n%s", gotReader.CanReachProgram("kill"), ledger)
	}
}

type fixtureToolLister struct {
	sess *api.Session
	list toolLister
}

func (l fixtureToolLister) List(ctx context.Context, filter platform.ToolFilter) ([]tools.ToolMeta, error) {
	if l.list == nil {
		return nil, nil
	}
	return l.list(ctx, l.sess, filter.ProfileID)
}
