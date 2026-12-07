package promptloop

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPreparationProjectsCallableToolsFromTheLivePlan(t *testing.T) {
	live := false
	procedureProfile := ""
	loop := NewPromptLoopForTest(PromptLoopDeps{Context: ContextDeps{
		Policy: registryTestPolicy{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}, {Name: "command_output", Deferred: true}}},
		LiveResources: func(context.Context, string) toolcontract.ResourcePresence {
			return toolcontract.ResourcePresence{CommandJobs: live}
		},
		ContextSurfaceDeps: ContextSurfaceDeps{
			ToolProcedures: func(_ context.Context, _ *api.Session, reader prompts.Reader) (string, error) {
				procedureProfile = reader.SurfaceID()
				return "Known tool procedures", nil
			},
		},
	}})
	sess := &api.Session{ID: "s1", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/tmp/project", Posture: api.SessionPostureBuild}
	frame := inject.CoordinatorTurnFrame{Machine: inject.Machine{ProfileID: prompts.CoordinatorProfileID}}
	for _, active := range []bool{false, true} {
		live = active
		request, err := loop.ProjectPreparation(t.Context(), sess, nil, []api.Message{{Role: api.MessageRoleSystem, Content: "Standing", PromptCacheBreakpoint: api.PromptCacheTierStanding}}, frame)
		projected := request.Tools
		testutil.FailErr(t, "project callable schemas", err)
		if procedureProfile != "implement_investigate" {
			t.Fatalf("procedure profile = %q, want resolved coordinator surface", procedureProfile)
		}
		if len(request.Messages) != 2 || request.Messages[0].PromptCacheBreakpoint != api.PromptCacheTierNone || request.Messages[1].Content != "Known tool procedures" || request.Messages[1].PromptCacheBreakpoint != api.PromptCacheTierStanding {
			t.Fatal("preparation omitted the callable tools' standing procedures")
		}
		actual, _ := mustCoordinatorToolsForTurn(t, loop, sess, frame)
		if !reflect.DeepEqual(projected, actual) || containsMeta(projected, "command_output") != active {
			t.Fatalf("projected schemas differ from live plan: projected=%v actual=%v active=%v", namesOf(projected), namesOf(actual), active)
		}
	}
}

type i7CountingTranscript struct {
	messages []api.Message
	reads    int
}

func (s *i7CountingTranscript) GetMessages(context.Context, string) ([]api.Message, error) {
	s.reads++
	return s.messages, nil
}

type i7CountingStateSource struct {
	transcript *i7CountingTranscript
	orient     *i7CountingOrientRecorder
	base       surface.ImplementSessionState
	readings   int
}

func (s *i7CountingStateSource) ForSession(ctx context.Context, sess *api.Session) surface.ImplementSessionState {
	s.readings++
	_, _ = s.transcript.GetMessages(ctx, sess.ID)
	st := s.base
	// Encode the post-write generation in BatchSeq and vary projection-visible
	// fields (VerifyCommand, ProgressMissing) on each board-orientation write so
	// any stale reading after a write visibly diverges from the fresh reference.
	st.BatchSeq = s.orient.writes + 1
	if s.orient.writes > 0 {
		st.VerifyCommand = fmt.Sprintf("verify-after-write-%d", s.orient.writes)
		st.ProgressMissing = s.orient.writes%2 == 1
	}
	return st
}

type i7CountingOrientRecorder struct {
	writes int
	phases []string
}

func (r *i7CountingOrientRecorder) RecordBoardOrientReady(context.Context, string, string) error {
	r.writes++
	return nil
}

func (r *i7CountingOrientRecorder) currentPhase() string {
	if len(r.phases) == 0 {
		return ""
	}
	idx := r.writes
	if idx >= len(r.phases) {
		idx = len(r.phases) - 1
	}
	return r.phases[idx]
}

type i7BoardHook struct {
	orient        *i7CountingOrientRecorder
	targetWrites  int
	orientedPhase string
	renders       int
	lastBlock     string
	staticBlock   string
	staticEmitted bool
}

func (b *i7BoardHook) PrependBoardIfChanged(_ context.Context, _ *api.Session, _ prompts.Reader, run api.CoordinatorRunContext) (string, bool) {
	if b.staticBlock != "" {
		if b.staticEmitted {
			return "", false
		}
		b.staticEmitted = true
		b.lastBlock = b.staticBlock
		return b.staticBlock, true
	}
	if b.targetWrites == 0 || b.orient.writes >= b.targetWrites {
		return "", false
	}
	phase := run.CurrentPhase
	if phase == "" {
		phase = fmt.Sprintf("pass-%d", b.renders)
	}
	if b.orientedPhase == phase && b.renders > 0 {
		return "", false
	}
	b.orientedPhase = phase
	b.renders++
	b.lastBlock = fmt.Sprintf("board-%s-%d", phase, b.renders)
	return b.lastBlock, true
}

func (b *i7BoardHook) WorkerBoard(context.Context, *api.Session, prompts.Reader) (string, bool) {
	return "", false
}

func (b *i7BoardHook) BoardInjectHash(string) string {
	return fmt.Sprintf("board-hash-%d", b.renders)
}

func (b *i7BoardHook) InvalidateOrientation(string) {
	b.orientedPhase = ""
}

type i7FrameSource struct {
	orient    *i7CountingOrientRecorder
	surfaceID string
	runID     string
	agents    []string
}

func (f *i7FrameSource) BuildCoordinatorTurnFrame(_ context.Context, _ string, _ *api.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{
		WorkflowRevision: int64(f.orient.writes + 1),
		RunContext: api.CoordinatorRunContext{
			RunID:                   f.runID,
			CurrentPhase:            f.orient.currentPhase(),
			PhaseCoordinatorSurface: f.surfaceID,
			AllowedAgents:           append([]string(nil), f.agents...),
		},
		Machine: inject.Machine{ProfileID: prompts.CoordinatorProfileID},
	}, nil
}

type i7SynthesisEvidence struct {
	calls     int
	lastState surface.ImplementSessionState
}

func (s *i7SynthesisEvidence) SynthesisEvidenceForAssembly(_ context.Context, _ *api.Session, _ string, st surface.ImplementSessionState) string {
	s.calls++
	s.lastState = st
	return fmt.Sprintf("synthesis-gen-%d-verify-%s", st.BatchSeq, st.VerifyCommand)
}

type i7PolicyStub struct {
	metas []tools.ToolMeta
}

func (p i7PolicyStub) ListForPrompt(context.Context, *api.Session, string) []tools.ToolMeta {
	return p.metas
}

func (i7PolicyStub) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}

var _ toolpolicy.Engine = i7PolicyStub{}

func generateI7Transcript(rng *rand.Rand, count int) []api.Message {
	msgs := make([]api.Message, count)
	for i := 0; i < count; i++ {
		if i%2 == 0 {
			msgs[i] = api.Message{
				ID:      fmt.Sprintf("m-%d", i),
				Role:    api.MessageRoleUser,
				Content: fmt.Sprintf("request-%d", i),
			}
		} else {
			msgs[i] = api.Message{
				ID:      fmt.Sprintf("m-%d", i),
				Role:    api.MessageRoleAssistant,
				Content: fmt.Sprintf("reply-%d", i),
			}
		}
	}
	return msgs
}

type i7TurnShape struct {
	transcriptLen    int
	surfaceID        string
	iteration        int
	surfaceMoved     bool
	framePresent     bool
	portableMode     int // 0=none, 1=prose, 2=action
	boardWrites      int
	verifyCommand    string
	workersInFlight  int
	batchReady       bool
	wrapupGatesReady bool
}

type i7RunResult struct {
	req                    coordinatorTurnRequest
	stateReadings          int
	transcriptReads        int
	boardWrites            int
	finalBoardBlock        string
	synthesisState         surface.ImplementSessionState
	turnReaderFrames       []inject.CoordinatorTurnFrame
	turnReaderWritesAtCall []int
	writeBackFrame         *inject.CoordinatorTurnFrame
}

type i7Fixture struct {
	history        []api.Message
	sess           *api.Session
	transcript     *i7CountingTranscript
	orient         *i7CountingOrientRecorder
	orientRecorder assembly.BoardOrientReadyRecorder
	stateSrc       *i7CountingStateSource
	board          *i7BoardHook
	frameSrc       *i7FrameSource
	synth          *i7SynthesisEvidence
	ctxDeps        ContextDeps
}

func i7PolicyToolMetas() []tools.ToolMeta {
	return []tools.ToolMeta{
		{Name: "command", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "python", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "read", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "edit", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "task", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "wait", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "update_progress", ArgsSchema: map[string]any{"type": "object"}},
		{Name: "request_tools", ArgsSchema: map[string]any{"type": "object"}},
	}
}

func newI7Fixture(
	profiles []sandbox.ToolProfile,
	shape i7TurnShape,
	independentRef bool,
	refFinalWrites int,
	refFinalBoardBlock string,
) *i7Fixture {
	rng := rand.New(rand.NewPCG(uint64(shape.transcriptLen+1), 99))
	history := generateI7Transcript(rng, shape.transcriptLen)
	sess := &api.Session{
		ID:            "coord-i7",
		ProjectID:     "proj-i7",
		AgentType:     "coordinator",
		Mode:          api.SessionModeAgent,
		Posture:       api.SessionPostureBuild,
		WorkspacePath: "/tmp/i7-workspace",
	}
	transcript := &i7CountingTranscript{messages: history}
	orient := &i7CountingOrientRecorder{phases: []string{"boot", "work", "verify"}}
	if independentRef {
		// Independent reference starts directly at the post-write state and
		// phase, never observing pre-write state, and takes fresh readings at
		// TurnReader and coordinatorToolsForTurn.
		orient.writes = refFinalWrites
	}
	stateSrc := &i7CountingStateSource{
		transcript: transcript,
		orient:     orient,
		base: surface.ImplementSessionState{
			VerifyCommand:          shape.verifyCommand,
			WorkersInFlight:        shape.workersInFlight,
			BatchReadyForSynthesis: shape.batchReady,
			WrapupGatesLoaded:      shape.wrapupGatesReady,
		},
	}
	board := &i7BoardHook{orient: orient, targetWrites: shape.boardWrites}
	var orientRecorder assembly.BoardOrientReadyRecorder = orient
	if independentRef {
		orientRecorder = nil
		board.targetWrites = 0
		if shape.iteration == 0 {
			board.staticBlock = refFinalBoardBlock
		}
	}
	frameSrc := &i7FrameSource{
		orient:    orient,
		surfaceID: shape.surfaceID,
		runID:     "run-i7",
		agents:    []string{"implementer", "skeptic"},
	}
	hostFacts := prompts.HostFacts{
		SessionMode:    string(api.SessionModeAgent),
		Profiles:       profiles,
		RootCount:      1,
		WebSearch:      true,
		SpawnAllowlist: spawn.AmbientAllowedAgents(),
	}
	ctxDeps := ContextDeps{
		Policy:                i7PolicyStub{metas: i7PolicyToolMetas()},
		ImplementSessionState: stateSrc.ForSession,
		LoadedTools:           func(string) map[string]bool { return map[string]bool{"command": true} },
		ProjectRootCount:      func(context.Context, *api.Session) int { return 1 },
		HostFacts:             func(context.Context, *api.Session) (prompts.HostFacts, error) { return hostFacts, nil },
		ContextSurfaceDeps: ContextSurfaceDeps{
			WebSearchEnabled: func() bool { return true },
			CoordinatorFrame: frameSrc,
		},
	}
	return &i7Fixture{
		history:        history,
		sess:           sess,
		transcript:     transcript,
		orient:         orient,
		orientRecorder: orientRecorder,
		stateSrc:       stateSrc,
		board:          board,
		frameSrc:       frameSrc,
		synth:          &i7SynthesisEvidence{},
		ctxDeps:        ctxDeps,
	}
}

func newI7Engine(
	f *i7Fixture,
	pe *prompts.FileTemplateEngine,
	shape i7TurnShape,
	independentRef bool,
	refFinalBoardBlock string,
	turnReaderFrames *[]inject.CoordinatorTurnFrame,
	turnReaderWritesAtCall *[]int,
) *assembly.AssemblyEngine {
	engine := &assembly.AssemblyEngine{}
	engine.BeginPromptTurn(f.sess.ID)
	if shape.iteration > 0 {
		turn := engine.Cache().LoadTurn(f.sess.ID)
		turn.Iteration = shape.iteration
		turn.BoardBlock = "prior-board"
		turn.SurfaceID = shape.surfaceID
		if independentRef {
			if refFinalBoardBlock != "" {
				turn.BoardBlock = refFinalBoardBlock
			}
			turn.BoardSurfaceID = shape.surfaceID
		} else if shape.surfaceMoved {
			turn.BoardSurfaceID = "implement_routing"
			if turn.SurfaceID == "implement_routing" {
				turn.BoardSurfaceID = surface.SurfaceImplementPark
			}
		} else {
			turn.BoardSurfaceID = shape.surfaceID
		}
	}
	engine.SetDeps(assembly.AssemblyDeps{
		Prompts:               pe,
		Injects:               prompts.NewInjectRenderer(pe),
		CoordinatorFrame:      f.frameSrc,
		Board:                 f.board,
		BoardOrientReady:      f.orientRecorder,
		ImplementSessionState: f.stateSrc.ForSession,
		SynthesisEvidence:     f.synth,
		WebSearchEnabled:      func() bool { return true },
		WorkspaceRoots: func(context.Context, *api.Session) ([]map[string]any, int, string, int) {
			return []map[string]any{{"path": f.sess.WorkspacePath}}, 1, f.sess.WorkspacePath, 0
		},
		TurnReader: func(ctx context.Context, s *api.Session, h []api.Message, fr inject.CoordinatorTurnFrame) (prompts.Reader, error) {
			*turnReaderFrames = append(*turnReaderFrames, fr)
			*turnReaderWritesAtCall = append(*turnReaderWritesAtCall, f.orient.writes)
			if independentRef {
				fr.SessionState = nil
			}
			return TurnReader(ctx, f.ctxDeps, s, h, fr)
		},
	})
	return engine
}

func newI7TurnState(t *testing.T, f *i7Fixture, shape i7TurnShape) *promptLoopTurnState {
	t.Helper()
	st := &promptLoopTurnState{}
	if shape.framePresent {
		initialFrame, err := f.frameSrc.BuildCoordinatorTurnFrame(t.Context(), f.sess.ID, f.sess)
		testutil.FailErr(t, "initial frame", err)
		st.coordinatorFrame = initialFrame
		st.coordinatorFrameReady = true
	}
	switch shape.portableMode {
	case 1:
		st.output.portable = &portableRecovery{
			failure:     &failure.ProviderOutputTruncatedError{ToolName: "command"},
			instruction: api.Message{Role: api.MessageRoleSystem, Content: "recover-prose"},
		}
	case 2:
		basis := api.Message{Role: api.MessageRoleAssistant, Content: "plan-basis"}
		st.output.portable = &portableRecovery{
			failure:     &failure.ProviderOutputTruncatedError{ToolName: "command"},
			instruction: api.Message{Role: api.MessageRoleSystem, Content: "recover-action"},
			actionBasis: &basis,
		}
	}
	return st
}

func runI7Build(
	t *testing.T,
	pe *prompts.FileTemplateEngine,
	profiles []sandbox.ToolProfile,
	shape i7TurnShape,
	independentRef bool,
	refFinalWrites int,
	refFinalBoardBlock string,
) i7RunResult {
	t.Helper()
	f := newI7Fixture(profiles, shape, independentRef, refFinalWrites, refFinalBoardBlock)
	var (
		turnReaderFrames       []inject.CoordinatorTurnFrame
		turnReaderWritesAtCall []int
		writeBackFrame         *inject.CoordinatorTurnFrame
	)
	engine := newI7Engine(f, pe, shape, independentRef, refFinalBoardBlock, &turnReaderFrames, &turnReaderWritesAtCall)
	f.ctxDeps.BuildMessages = func(ctx context.Context, s *api.Session, h []api.Message, fr *inject.CoordinatorTurnFrame) ([]api.Message, error) {
		msgs, err := engine.BuildCompletionMessages(ctx, s, h, fr)
		if err != nil {
			return nil, err
		}
		if fr != nil {
			cp := *fr
			writeBackFrame = &cp
			if independentRef {
				fr.SessionState = nil
			}
		}
		return msgs, nil
	}

	turn := NewPromptLoop(PromptLoopDeps{Context: f.ctxDeps}).Model
	st := newI7TurnState(t, f, shape)
	req, err := turn.buildTurnRequest(t.Context(), f.sess, f.sess.ID, f.history, prompts.CoordinatorProfileID, shape.iteration, 8, false, st)
	testutil.FailErr(t, "buildTurnRequest", err)

	// SessionState must never outlive its request on st.coordinatorFrame.
	if st.coordinatorFrame.SessionState != nil {
		t.Fatalf("st.coordinatorFrame.SessionState leaked past buildTurnRequest")
	}

	finalBlock := f.board.lastBlock
	if finalBlock == "" && shape.iteration > 0 {
		finalBlock = engine.Cache().LoadTurn(f.sess.ID).BoardBlock
	}
	return i7RunResult{
		req:                    req,
		stateReadings:          f.stateSrc.readings,
		transcriptReads:        f.transcript.reads,
		boardWrites:            f.orient.writes,
		finalBoardBlock:        finalBlock,
		synthesisState:         f.synth.lastState,
		turnReaderFrames:       turnReaderFrames,
		turnReaderWritesAtCall: turnReaderWritesAtCall,
		writeBackFrame:         writeBackFrame,
	}
}

func messagesContain(msgs []api.Message, needle string) bool {
	for _, m := range msgs {
		if strings.Contains(m.Content, needle) {
			return true
		}
	}
	return false
}

// TestBuildTurnRequestBoundsStateAndTranscriptReadings verifies I7 across
// generated transcripts (1 to 2,000 messages) and coordinator turn shapes.
func TestBuildTurnRequestBoundsStateAndTranscriptReadings(t *testing.T) {
	registry, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load OAR bindings", err)
	previous := anchor.DefaultRegistry()
	anchor.SetDefaultRegistry(registry)
	t.Cleanup(func() { anchor.SetDefaultRegistry(previous) })

	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{
		ModuleRoot: filepath.Join(testutil.CheckoutRoot(t), "lycaon"),
	})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)

	surfaces := []string{
		"implement_routing",
		"implement_investigate",
		surface.SurfaceImplementDispatch,
		surface.SurfaceImplementPark,
		"implement_synthesis",
		"review_adjudicate",
	}
	transcriptLengths := []int{1, 12, 199, 750, 2000}
	rng := rand.New(rand.NewPCG(42, 20261206))

	shapes := []i7TurnShape{
		// Explicit boundary coverage: 2000 messages + 2 board writes, frame absent + 1 write,
		// surface move on iteration 1 + 1 write, and portable recovery (prose and action).
		{transcriptLen: 2000, surfaceID: "implement_investigate", iteration: 0, framePresent: true, boardWrites: 2, verifyCommand: "verify-before-write"},
		{transcriptLen: 199, surfaceID: "implement_routing", iteration: 0, framePresent: false, boardWrites: 1, verifyCommand: "verify-before-write"},
		{transcriptLen: 50, surfaceID: surface.SurfaceImplementPark, iteration: 1, surfaceMoved: true, framePresent: true, boardWrites: 1, verifyCommand: "verify-before-write"},
		{transcriptLen: 25, surfaceID: "implement_investigate", iteration: 0, framePresent: true, portableMode: 1, boardWrites: 0, verifyCommand: "verify-before-write"},
		{transcriptLen: 25, surfaceID: "implement_investigate", iteration: 0, framePresent: true, portableMode: 2, boardWrites: 0, verifyCommand: "verify-before-write"},
	}
	for i := 0; i < 20; i++ {
		iter := rng.IntN(2)
		surf := surfaces[rng.IntN(len(surfaces))]
		framePresent := rng.IntN(2) == 1
		workersInFlight := rng.IntN(2)
		boardWrites := rng.IntN(3)
		portable := 0
		if surf == "implement_investigate" && framePresent && workersInFlight == 0 && boardWrites == 0 {
			portable = rng.IntN(3)
		}
		shapes = append(shapes, i7TurnShape{
			transcriptLen:    transcriptLengths[rng.IntN(len(transcriptLengths))],
			surfaceID:        surf,
			iteration:        iter,
			surfaceMoved:     iter > 0 && rng.IntN(2) == 1,
			framePresent:     framePresent,
			portableMode:     portable,
			boardWrites:      boardWrites,
			verifyCommand:    []string{"", "verify-before-write"}[rng.IntN(2)],
			workersInFlight:  workersInFlight,
			batchReady:       rng.IntN(2) == 1,
			wrapupGatesReady: rng.IntN(2) == 1,
		})
	}

	for idx, shape := range shapes {
		got := runI7Build(t, pe, profiles, shape, false, 0, "")
		ref := runI7Build(t, pe, profiles, shape, true, got.boardWrites, got.finalBoardBlock)

		w := got.boardWrites
		if shape.boardWrites > 0 && (shape.iteration == 0 || shape.surfaceMoved) && w == 0 {
			t.Fatalf("shape %d (%+v): expected board-orientation writes > 0, got 0", idx, shape)
		}
		if shape.boardWrites > 0 && shape.iteration == 0 && w != shape.boardWrites {
			t.Fatalf("shape %d (%+v): board writes = %d, want %d", idx, shape, w, shape.boardWrites)
		}

		maxStateReadings := 1 + w
		if !shape.framePresent && shape.portableMode == 0 {
			maxStateReadings = 2 + w
		}
		if got.stateReadings > maxStateReadings {
			t.Fatalf("shape %d (%+v): state readings = %d, want <= %d (W=%d)",
				idx, shape, got.stateReadings, maxStateReadings, w)
		}
		if got.transcriptReads > 2+w {
			t.Fatalf("shape %d (%+v): transcript reads = %d, want <= %d (W=%d)",
				idx, shape, got.transcriptReads, 2+w, w)
		}

		// When board-orientation writes occurred, verify the post-write state
		// change is actually visible in the projected messages and synthesis input.
		if w > 0 {
			wantVerify := fmt.Sprintf("verify-after-write-%d", w)
			if got.synthesisState.BatchSeq != w+1 || got.synthesisState.VerifyCommand != wantVerify {
				t.Fatalf("shape %d: synthesis evidence received stale state %+v, want BatchSeq=%d VerifyCommand=%q",
					idx, got.synthesisState, w+1, wantVerify)
			}
			if !messagesContain(got.req.Req.Messages, wantVerify) {
				t.Fatalf("shape %d: projected messages do not reflect post-write state %q", idx, wantVerify)
			}
		}

		// Every frame handed to TurnReader must carry a SessionState taken at
		// or after the writes performed up to that point.
		for i, f := range got.turnReaderFrames {
			if f.SessionState == nil {
				t.Fatalf("shape %d: TurnReader call %d received nil SessionState", idx, i)
			}
			wantGen := got.turnReaderWritesAtCall[i] + 1
			if f.SessionState.BatchSeq != wantGen {
				t.Fatalf("shape %d: TurnReader call %d SessionState generation = %d, want %d",
					idx, i, f.SessionState.BatchSeq, wantGen)
			}
		}

		// When a frame was passed in (or portable recovery passed a frame), the
		// frame written back must carry a reading taken after the last write.
		if got.writeBackFrame != nil {
			if got.writeBackFrame.SessionState == nil {
				t.Fatalf("shape %d: write-back frame has nil SessionState", idx)
			}
			wantGen := w + 1
			if got.writeBackFrame.SessionState.BatchSeq != wantGen {
				t.Fatalf("shape %d: write-back frame SessionState generation = %d, want %d (W=%d)",
					idx, got.writeBackFrame.SessionState.BatchSeq, wantGen, w)
			}
		}

		// Assembled request must equal the independent post-write fresh-reading reference.
		if !reflect.DeepEqual(got.req.Req.Messages, ref.req.Req.Messages) {
			t.Fatalf("shape %d (%+v): assembled messages differ from independent post-write reference", idx, shape)
		}
		if !reflect.DeepEqual(got.req.Req.Tools, ref.req.Req.Tools) {
			t.Fatalf("shape %d (%+v): assembled tools differ from independent post-write reference", idx, shape)
		}
		if got.req.Req.ToolUse != ref.req.Req.ToolUse || got.req.SurfaceID != ref.req.SurfaceID {
			t.Fatalf("shape %d: toolUse/surface differ: got (%v,%q) want (%v,%q)",
				idx, got.req.Req.ToolUse, got.req.SurfaceID, ref.req.Req.ToolUse, ref.req.SurfaceID)
		}
		if !slices.Equal(got.req.ToolPlan.ImmediateNames(), ref.req.ToolPlan.ImmediateNames()) {
			t.Fatalf("shape %d: tool plan immediate names differ", idx)
		}
		if got.req.Req.Debug.ReaderFingerprint != ref.req.Req.Debug.ReaderFingerprint {
			t.Fatalf("shape %d: reader fingerprint differs: got %q want %q",
				idx, got.req.Req.Debug.ReaderFingerprint, ref.req.Req.Debug.ReaderFingerprint)
		}
	}
}

// TestBuildTurnRequestCancellationDoesNotLeakSessionState verifies that when
// BuildMessages fails or is cancelled after stamping SessionState onto the
// passed frame, st.coordinatorFrame.SessionState remains nil and a subsequent
// request does not inherit stale state.
func TestBuildTurnRequestCancellationDoesNotLeakSessionState(t *testing.T) {
	t.Parallel()

	sess := &api.Session{
		ID:        "coord-cancel",
		ProjectID: "proj-cancel",
		AgentType: "coordinator",
		Mode:      api.SessionModeAgent,
		Posture:   api.SessionPostureBuild,
	}
	st := &promptLoopTurnState{
		coordinatorFrame: inject.CoordinatorTurnFrame{
			RunContext: api.CoordinatorRunContext{RunID: "run-cancel", CurrentPhase: "work"},
		},
		coordinatorFrameReady: true,
	}

	var calls int
	var seenIncoming []bool
	ctxDeps := ContextDeps{
		BuildMessages: func(_ context.Context, _ *api.Session, _ []api.Message, f *inject.CoordinatorTurnFrame) ([]api.Message, error) {
			calls++
			seenIncoming = append(seenIncoming, f != nil && f.SessionState != nil)
			if f != nil {
				stamped := surface.ImplementSessionState{BatchSeq: calls}
				f.SessionState = &stamped
			}
			return nil, context.Canceled
		},
	}
	turn := NewPromptLoop(PromptLoopDeps{Context: ctxDeps}).Model

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := turn.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 4, false, st); !errors.Is(err, context.Canceled) {
		t.Fatalf("first buildTurnRequest err = %v, want context.Canceled", err)
	}
	if st.coordinatorFrame.SessionState != nil {
		t.Fatal("st.coordinatorFrame.SessionState leaked after cancelled BuildMessages")
	}

	if _, err := turn.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 1, 4, false, st); !errors.Is(err, context.Canceled) {
		t.Fatalf("second buildTurnRequest err = %v, want context.Canceled", err)
	}
	if len(seenIncoming) != 2 || seenIncoming[0] || seenIncoming[1] {
		t.Fatalf("BuildMessages observed leaked incoming SessionState: %v", seenIncoming)
	}
}
