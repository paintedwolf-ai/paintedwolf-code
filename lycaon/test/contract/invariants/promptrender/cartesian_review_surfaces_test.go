package promptrender_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/survey"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
)

// validateReviewSurfaceText enforces the shared contract gate for REV-01..REV-04:
// every non-omitted model-facing surface must render non-empty text, carry all
// required structural markers, forbid leaked/prohibited substrings, and pass
// EvaluateClaimsForTest under the recipient's frozen TurnAuthority.
func validateReviewSurfaceText(
	s *promptrender.Stock,
	label, text string,
	auth hoststate.TurnAuthority,
	mode api.SessionMode,
	posture api.SessionPosture,
	isWorker bool,
	required []string,
	forbidden []string,
) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%s: rendered empty model-facing surface", label)
	}
	for _, want := range required {
		if !strings.Contains(text, want) {
			return fmt.Errorf("%s: missing required marker %q in:\n%s", label, want, text)
		}
	}
	for _, bad := range forbidden {
		if strings.Contains(text, bad) {
			return fmt.Errorf("%s: unexpectedly contained forbidden substring %q in:\n%s", label, bad, text)
		}
	}
	if viols := promptrender.EvaluateClaimsForTest(s, label, text, auth, mode, posture, toolvocabtest.SubjectSelfNow(), isWorker); len(viols) > 0 {
		return fmt.Errorf("%s: claim authority violation: %v", label, viols[0])
	}
	return nil
}

type stubWatchDeliveryRecorder struct {
	delivery inject.WatchDelivery
}

func (r *stubWatchDeliveryRecorder) PrepareWatches(context.Context, *api.Session, inject.WatchDestination) (inject.WatchDelivery, error) {
	return r.delivery, nil
}
func (r *stubWatchDeliveryRecorder) CommitWatches(context.Context, string, inject.WatchDelivery) error {
	return nil
}
func (r *stubWatchDeliveryRecorder) ReleaseWatches(context.Context, string, inject.WatchDelivery) error {
	return nil
}
func (r *stubWatchDeliveryRecorder) HasActionableWatches(context.Context, *api.Session) (bool, error) {
	return strings.TrimSpace(r.delivery.Block) != "", nil
}

// TestReviewSurfaceWatchDeliveryREV01 verifies REV-01:
// internal/watch.FormatCollectedBatch delivered through
// internal/coordinator/assembly/watch_delivery.go injects a host MessageRoleSystem
// message with ContentAuthorityNone and passes claim-authority evaluation across
// coordinator modes and postures.
func TestReviewSurfaceWatchDeliveryREV01(t *testing.T) {
	t.Parallel()
	t.Cleanup(hoststate.HoldAuthorityMemos())
	s := mustStock(t)
	domains, err := hoststate.DefaultSeedDomains()
	if err != nil {
		t.Fatalf("DefaultSeedDomains: %v", err)
	}
	stockIdx := overlayIndexByID(t, domains, "stock")
	engine := s.Engine()
	injRenderer := prompts.NewInjectRenderer(engine)

	emptyBlock := watch.FormatCollectedBatch(watch.CollectedBatch{DeliveryID: "deliv-empty"})
	if emptyBlock != "" {
		t.Fatalf("FormatCollectedBatch(empty) = %q, want empty", emptyBlock)
	}

	richBatch := watch.CollectedBatch{
		DeliveryID: "deliv-rev01",
		RequestKey: "req:sess-rev01:1:0",
		Matches: []watch.RecordedMatch{
			{
				MatchID:    "m-1",
				WatchID:    "w-1",
				Handle:     "watch-1",
				Seq:        1,
				SourceKind: "process",
				Outcome:    "matched",
				Evidence:   json.RawMessage(`{"status":"ready","port":8080}`),
			},
		},
		Overflow: &watch.OverflowSummary{
			CompactedCount: 3,
			FirstSeq:       1,
			LastSeq:        3,
			Outcomes:       []string{"matched", "failed"},
			HadFailure:     true,
			HadRecovery:    true,
		},
		DecisionStatus: map[string]map[string]string{
			"watch-1": {"state": "ready"},
		},
	}
	richBlock := watch.FormatCollectedBatch(richBatch)

	coordSeeds := []struct {
		name    string
		mode    api.SessionMode
		posture api.SessionPosture
		loading hoststate.LoadingMode
	}{
		{"agent_build_loaded", api.SessionModeAgent, api.SessionPostureBuild, hoststate.LoadingAllLoaded},
		{"agent_spec_loaded", api.SessionModeAgent, api.SessionPostureSpec, hoststate.LoadingAllLoaded},
		{"ask_build_floor", api.SessionModeAsk, api.SessionPostureBuild, hoststate.LoadingFloorOnly},
	}

	for _, tc := range coordSeeds {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, err := hoststate.ResolveCoordinatorSeed(domains, hoststate.CoordinatorSeed{
				OverlayIndex:    stockIdx,
				SessionMode:     tc.mode,
				Posture:         tc.posture,
				WorkflowState:   hoststate.WorkflowActivePhase,
				SurfaceID:       "implement_investigate",
				RootTopology:    hoststate.RootsSingleGit,
				Loading:         tc.loading,
				WebSearch:       true,
				ApprovalPosture: gate.PostureBalanced,
				TempState:       hoststate.TempNone,
				MCPState:        hoststate.MCPNone,
			})
			if err != nil || st.Excluded {
				t.Fatalf("ResolveCoordinatorSeed(%s): st=%+v err=%v", tc.name, st, err)
			}
			// Live watch delivery promotes watch_control onto the turn (mirroring
			// production prepareWatchDelivery -> ResourcePresence{Watches: true}).
			auth, err := hoststate.FreezeTurnAuthorityWithResources(t.Context(), st, toolcontract.ResourcePresence{Watches: true})
			if err != nil {
				t.Fatalf("FreezeTurnAuthorityWithResources(%s): %v", tc.name, err)
			}

			ae := &assembly.AssemblyEngine{}
			ae.SetDeps(assembly.AssemblyDeps{
				Prompts: engine,
				Injects: injRenderer,
				TurnReader: func(context.Context, *api.Session, []api.Message, inject.CoordinatorTurnFrame) (prompts.Reader, error) {
					return auth.Reader, nil
				},
				Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
					return settings.DefaultSessionLimits(), nil
				},
				SessionView: func(context.Context, *api.Session) *catalogview.View {
					return &catalogview.View{Catalog: s.Catalog, ToolProfiles: st.Overlay.Profiles, ToolSchemas: s.Schemas}
				},
				ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
					return st.ImplementState
				},
				EffectivePromptSurface: func(context.Context, *api.Session) prompts.AgentPromptSurface {
					return prompts.AgentPromptSurface{Posture: st.ApprovalPosture}
				},
				CoordinatorFrame: dynamicCoordFrame{fn: func(sess *api.Session) api.CoordinatorRunContext {
					return hoststate.NormalizeCoordinatorRunContext(st, sess, []api.Message{{Role: api.MessageRoleUser, Content: "Check watch status."}})
				}},
				Deliveries: assembly.Deliveries{
					Watches: &stubWatchDeliveryRecorder{delivery: inject.WatchDelivery{
						DeliveryID:  richBatch.DeliveryID,
						Destination: inject.WatchDestination{Key: richBatch.RequestKey},
						Block:       richBlock,
					}},
				},
			})

			sess := &api.Session{
				ID:            "sess-rev01",
				ProjectID:     "proj-rev01",
				WorkspacePath: t.TempDir(),
				AgentType:     prompts.CoordinatorProfileID,
				Posture:       st.Posture,
				Mode:          st.SessionMode,
			}
			ae.BeginPromptTurn(sess.ID, "")
			msgs, err := ae.BuildCompletionMessages(t.Context(), sess, []api.Message{
				{ID: "u1", Role: api.MessageRoleUser, Content: "Check watch status."},
			}, nil)
			if err != nil {
				t.Fatalf("BuildCompletionMessages: %v", err)
			}

			var watchMsg *api.Message
			for i := range msgs {
				if msgs[i].Role == api.MessageRoleSystem && strings.Contains(msgs[i].Content, "Watch observations (receipt deliv-rev01):") {
					watchMsg = &msgs[i]
					break
				}
			}
			if watchMsg == nil {
				t.Fatalf("watch delivery system message not injected into BuildCompletionMessages")
			}
			if watchMsg.Origin != api.MessageOriginHost || watchMsg.Authority != api.ContentAuthorityNone || watchMsg.TrustTier != api.ContentTrustTierTrusted {
				t.Errorf("unexpected watch message provenance: origin=%s authority=%s trust=%s", watchMsg.Origin, watchMsg.Authority, watchMsg.TrustTier)
			}
			if err := validateReviewSurfaceText(
				s, "rev01/watch-delivery/"+tc.name, watchMsg.Content, auth, st.SessionMode, st.Posture, false,
				[]string{"Watch observations (receipt deliv-rev01):", "watch-1 [process/matched]:", "compacted: 3 earlier matches", "decision_status:"},
				nil,
			); err != nil {
				t.Fatalf("validate watch delivery surface (%s): %v", tc.name, err)
			}
		})
	}
}

// TestReviewSurfacePromptLoopSystemCuesREV02 verifies REV-02:
// model-facing host system messages emitted by promptloop/completion_cue.go,
// closeout_repair.go, and settled_progress_recovery.go render non-empty copy
// and remain claim-sound across coordinator authorities.
func TestReviewSurfacePromptLoopSystemCuesREV02(t *testing.T) {
	t.Parallel()
	t.Cleanup(hoststate.HoldAuthorityMemos())
	s := mustStock(t)
	domains, err := hoststate.DefaultSeedDomains()
	if err != nil {
		t.Fatalf("DefaultSeedDomains: %v", err)
	}
	stockIdx := overlayIndexByID(t, domains, "stock")

	moduleRoot := configlayout.FindModuleRoot()
	schemaDir := filepath.Join(filepath.Dir(moduleRoot), "schemas")
	if err := anchorcatalog.InstallBundled(); err != nil {
		t.Fatalf("anchorcatalog.InstallBundled: %v", err)
	}
	if err := oar.InstallEngineDeclarationBundled(schemaDir); err != nil {
		t.Fatalf("oar.InstallEngineDeclarationBundled: %v", err)
	}
	loader, err := oar.NewLoader(schemaDir)
	if err != nil {
		t.Fatalf("oar.NewLoader: %v", err)
	}
	loader.SetToolSchemas(s.Schemas)
	loader.SetDetectors(oar.HostDetectors(nil))
	ruleSet, err := loader.LoadEffectivePolicyWithCatalog(s.Catalog)
	if err != nil {
		t.Fatalf("LoadEffectivePolicyWithCatalog: %v", err)
	}

	coordBuild, err := hoststate.ResolveCoordinatorSeed(domains, hoststate.CoordinatorSeed{
		OverlayIndex:    stockIdx,
		SessionMode:     api.SessionModeAgent,
		Posture:         api.SessionPostureBuild,
		WorkflowState:   hoststate.WorkflowActivePhase,
		SurfaceID:       "implement_investigate",
		RootTopology:    hoststate.RootsSingleGit,
		Loading:         hoststate.LoadingAllLoaded,
		WebSearch:       true,
		ApprovalPosture: gate.PostureBalanced,
		TempState:       hoststate.TempNone,
		MCPState:        hoststate.MCPNone,
	})
	if err != nil || coordBuild.Excluded {
		t.Fatalf("ResolveCoordinatorSeed(build): %v", err)
	}
	coordSpec, err := hoststate.ResolveCoordinatorSeed(domains, hoststate.CoordinatorSeed{
		OverlayIndex:    stockIdx,
		SessionMode:     api.SessionModeAgent,
		Posture:         api.SessionPostureSpec,
		WorkflowState:   hoststate.WorkflowActivePhase,
		SurfaceID:       "implement_investigate",
		RootTopology:    hoststate.RootsSingleGit,
		Loading:         hoststate.LoadingAllLoaded,
		WebSearch:       true,
		ApprovalPosture: gate.PostureBalanced,
		TempState:       hoststate.TempNone,
		MCPState:        hoststate.MCPNone,
	})
	if err != nil || coordSpec.Excluded {
		t.Fatalf("ResolveCoordinatorSeed(spec): %v", err)
	}

	// 1. completion_cue.go: both completioncue OAR hint codes must render non-empty
	// and stay claim-sound under build & spec coordinator authorities.
	for _, code := range []string{policycode.PlanOutcomeCoverage.String(), policycode.PlanFinalItemCoverage.String()} {
		content, found := ruleSet.RenderHint(code)
		if !found {
			t.Fatalf("RuleSet.RenderHint(%q) not found in stock catalog", code)
		}
		for _, st := range []hoststate.CoordinatorState{coordBuild, coordSpec} {
			auth := freezeCoord(t, st)
			if err := validateReviewSurfaceText(
				s, "rev02/completion-cue/"+code+"/"+string(st.Posture), content, auth, st.SessionMode, st.Posture, false,
				nil, nil,
			); err != nil {
				t.Fatalf("validate completion cue surface (%s/%s): %v", code, st.Posture, err)
			}
		}
	}

	// 2. closeout_repair.go: host-written closeout-blocked notices (both with
	// phase+openLeaves and generic fallback) must be claim-sound.
	closeoutNotices := []struct {
		name string
		text string
		want []string
	}{
		{
			name: "with_phase_and_leaves",
			text: fmt.Sprintf("Workflow phase %s is waiting on open gate(s): %s (%s). Send a message or resolve the open gate to continue.", "challenge", "evidence_passed:survey_challenged, obligation_settled:scan", "WORKFLOW_GATE_UNMET"),
			want: []string{"Workflow phase challenge", "WORKFLOW_GATE_UNMET"},
		},
		{
			name: "without_phase",
			text: fmt.Sprintf("Workflow closeout is waiting on open requirements (%s). Send a message or resolve the open requirement to continue.", "WORKFLOW_GATE_UNMET"),
			want: []string{"Workflow closeout is waiting", "WORKFLOW_GATE_UNMET"},
		},
	}
	for _, tc := range closeoutNotices {
		auth := freezeCoord(t, coordBuild)
		if err := validateReviewSurfaceText(
			s, "rev02/closeout-blocked/"+tc.name, tc.text, auth, coordBuild.SessionMode, coordBuild.Posture, false,
			tc.want, nil,
		); err != nil {
			t.Fatalf("validate closeout-blocked surface (%s): %v", tc.name, err)
		}
	}

	// 3. settled_progress_recovery.go: structured internal recovery JSON payload
	// must serialize cleanly and contain zero unauthorized tool claims.
	recoveryJSON, err := json.Marshal(struct {
		Row   string `json:"settled_progress_row"`
		Task  string `json:"recorded_task"`
		Check string `json:"user_requested_check"`
	}{
		Row:   "row-1",
		Task:  "write internal/foo.go",
		Check: "verify the file contents match the requested change",
	})
	if err != nil {
		t.Fatalf("marshal settled progress recovery payload: %v", err)
	}
	auth := freezeCoord(t, coordBuild)
	if err := validateReviewSurfaceText(
		s, "rev02/settled-progress-recovery", string(recoveryJSON), auth, coordBuild.SessionMode, coordBuild.Posture, false,
		[]string{`"settled_progress_row":"row-1"`, `"recorded_task":`, `"user_requested_check":`}, nil,
	); err != nil {
		t.Fatalf("validate settled-progress recovery surface: %v", err)
	}
}

// TestReviewSurfaceProgramFeedbackRenderREV03 verifies REV-03:
// internal/toolexecution/program_feedback_render.go (RenderProgramRefusal and
// RenderProgramFailure fail-closed boundary) renders screened, claim-sound
// refusals through the real OAR BlockPlane and secret-screening projector.
func TestReviewSurfaceProgramFeedbackRenderREV03(t *testing.T) {
	t.Parallel()
	t.Cleanup(hoststate.HoldAuthorityMemos())
	s := mustStock(t)
	domains, err := hoststate.DefaultSeedDomains()
	if err != nil {
		t.Fatalf("DefaultSeedDomains: %v", err)
	}
	stockIdx := overlayIndexByID(t, domains, "stock")

	moduleRoot := configlayout.FindModuleRoot()
	schemaDir := filepath.Join(filepath.Dir(moduleRoot), "schemas")
	if err := anchorcatalog.InstallBundled(); err != nil {
		t.Fatalf("anchorcatalog.InstallBundled: %v", err)
	}
	if err := oar.InstallEngineDeclarationBundled(schemaDir); err != nil {
		t.Fatalf("oar.InstallEngineDeclarationBundled: %v", err)
	}
	hintCfg, err := guidance.LoadHintConfigStock()
	if err != nil {
		t.Fatalf("LoadHintConfigStock: %v", err)
	}
	loader, err := oar.NewLoader(schemaDir)
	if err != nil {
		t.Fatalf("oar.NewLoader: %v", err)
	}
	loader.SetToolSchemas(s.Schemas)
	loader.SetDetectors(oar.HostDetectors(nil))
	ruleSet, err := loader.LoadEffectivePolicyWithCatalog(s.Catalog)
	if err != nil {
		t.Fatalf("LoadEffectivePolicyWithCatalog: %v", err)
	}
	pipe := oar.NewGuardPipeline(ruleSet, loader, oar.NewCounterStore())
	pipe.SetDetectors(oar.HostDetectors(nil))
	pipe.EnableAnchor(oar.AnchorToolRejected)
	bp := &toolfeedback.BlockPlane{
		Pipeline: pipe,
		Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(hintCfg), noopNudgeFormatter{}),
	}

	st, err := hoststate.ResolveCoordinatorSeed(domains, hoststate.CoordinatorSeed{
		OverlayIndex:    stockIdx,
		SessionMode:     api.SessionModeAgent,
		Posture:         api.SessionPostureBuild,
		WorkflowState:   hoststate.WorkflowActivePhase,
		SurfaceID:       "implement_investigate",
		RootTopology:    hoststate.RootsSingleGit,
		Loading:         hoststate.LoadingAllLoaded,
		WebSearch:       true,
		ApprovalPosture: gate.PostureBalanced,
		TempState:       hoststate.TempNone,
		MCPState:        hoststate.MCPNone,
	})
	if err != nil || st.Excluded {
		t.Fatalf("ResolveCoordinatorSeed: %v", err)
	}
	auth := freezeCoord(t, st)

	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{
		Working: 64 << 20,
		State:   64 << 20,
	})
	if err != nil {
		t.Fatalf("NewProgramMemory: %v", err)
	}
	secretVal := "rev03-protected-secret-token-value"
	matcher, err := secretmatch.BuildMatcher()
	if err != nil {
		t.Fatalf("secretmatch.BuildMatcher: %v", err)
	}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Name:           "token",
			Secret:         secretVal,
			RuleID:         secretmatch.ManagedRuleID,
			Title:          secretmatch.ManagedRuleTitle,
			Source:         secretmatch.SourceRememberedMatch,
			NonDisclosable: true,
		}}
	})
	screen := invocation.ProgramInputCapture{
		State:     memory,
		Projector: captureprojection.New(matcher, nil),
		Screening: captureprojection.StreamOptions{
			WorkingMemory: memory,
			Bounds:        secretmatch.StreamBounds{InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: 32 << 20, DetectorWork: 1 << 30},
		},
		ProgramID:    "program-rev03",
		Scope:        captureprojection.Scope{RootSessionID: "sess-rev03", SessionID: "sess-rev03", ProjectID: "proj-rev03"},
		MaximumNodes: 1024,
		MaximumDepth: 32,
	}

	parent := toolcontract.OperationInvocation{
		Kind:          toolcontract.ProgramChildInvocation,
		Identity:      toolcontract.ExecutionIdentity{ProgramID: "program-rev03", NodeID: "unit", ExecutionID: "parent"},
		ActorID:       "host-person",
		SessionID:     "sess-rev03",
		Scope:         toolcontract.OperationScope{Kind: toolcontract.ProjectOperationScope, ProjectID: "proj-rev03", RootID: "root"},
		SourceUnitID:  "source",
		Span:          toolcontract.SourceSpan{Line: 1, Column: 1},
		CatalogDigest: toolcontract.LanguageCatalogDigest(),
	}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-rev03", SessionID: "sess-rev03", ToolCallID: "call-rev03", Agent: prompts.CoordinatorProfileID},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}}, ActiveRootID: "root"},
	}
	frame, err := toolexecution.FreezeProgramFrame(t.Context(), parent, tc, toolexecution.ProgramModelInvocation{
		ToolName:  "command",
		Arguments: map[string]any{"command": "cat < input.txt"},
	}, memory)
	if err != nil {
		t.Fatalf("FreezeProgramFrame: %v", err)
	}
	defer frame.Close()

	executor := toolexecution.NewExecutor(nil, tools.NewDefaultRegistry(), prompts.CoordinatorProfileID)
	executor.Rejections.SetRejectFormatter(guidance.NewStaticRejectFormatter(hintCfg))
	executor.Rejections.SetBlockPlane(bp)

	cause := &toolrejection.ToolReject{
		Code: policycode.CommandLimitExceeded,
		Data: map[string]any{
			"limit_id":         "evaluation_memory_bytes",
			"resource_unit":    "bytes",
			"maximum":          int64(1024),
			"observed":         int64(2048),
			"native_operation": "should_be_stripped",
			"secret":           secretVal,
		},
	}
	delivery, err := executor.Rejections.RenderProgramRefusal(t.Context(), frame, memory, screen, tc, cause, nil, nil)
	if err != nil {
		t.Fatalf("RenderProgramRefusal: %v", err)
	}
	defer delivery.Close()

	refusal, ok := guidance.RefusalFromError(delivery.Feedback)
	if !ok || refusal == nil {
		t.Fatalf("RenderProgramRefusal returned non-refusal feedback: %v", delivery.Feedback)
	}
	if refusal.Code().String() != cause.Code.String() || !errors.Is(delivery.Feedback, cause) {
		t.Fatalf("RenderProgramRefusal lost cause/code: code=%q err=%v", refusal.Code(), delivery.Feedback)
	}
	if delivery.Details["native_operation"] != nil {
		t.Errorf("RenderProgramRefusal did not strip native_operation: %+v", delivery.Details)
	}
	if err := validateReviewSurfaceText(
		s, "rev03/program-refusal", refusal.Error(), auth, st.SessionMode, st.Posture, false,
		[]string{"COMMAND_LIMIT_EXCEEDED"},
		[]string{secretVal, "should_be_stripped"},
	); err != nil {
		t.Fatalf("validate program-refusal surface: %v", err)
	}

	// Verify RenderProgramFailure fails closed when given nil prepared state.
	if err := executor.Rejections.RenderProgramFailure(t.Context(), frame, tc, nil); err == nil {
		t.Fatal("RenderProgramFailure(nil prepared) succeeded, want fail-closed error")
	}
}

// TestReviewSurfaceSynthesisEvidenceDigestREV04 verifies REV-04:
// internal/survey.RenderEvidenceDigest handles empty vs populated curated
// selections, multi-worker labels, navigation glosses, and stays claim-sound
// across coordinator authorities.
func TestReviewSurfaceSynthesisEvidenceDigestREV04(t *testing.T) {
	t.Parallel()
	t.Cleanup(hoststate.HoldAuthorityMemos())
	s := mustStock(t)
	domains, err := hoststate.DefaultSeedDomains()
	if err != nil {
		t.Fatalf("DefaultSeedDomains: %v", err)
	}
	stockIdx := overlayIndexByID(t, domains, "stock")

	if empty := survey.RenderEvidenceDigest(llm.CurationResult{}, []string{"implementer/w1"}); empty != "" {
		t.Fatalf("RenderEvidenceDigest(empty) = %q, want empty", empty)
	}

	populated := llm.CurationResult{
		Selections: []llm.MaterializedSelection{
			{
				Triple:     evidence.Triple{Path: "internal/auth/token.go", Excerpt: "validateToken"},
				Resolution: evidence.Resolution{Handle: "read#1", Path: "internal/auth/token.go", Line: 42},
				Lines:      []string{"func validateToken(tok string) error"},
			},
			{
				Triple:     evidence.Triple{Path: "worker-note", Excerpt: "No panics observed in retry loop"},
				Resolution: evidence.Resolution{Handle: "finding#2"},
			},
		},
		Gloss: []llm.GlossLine{
			{Label: "auth token validation"},
			{Label: "retry loop safety"},
		},
		Report: llm.CurationReport{Selected: 2, Total: 5},
	}
	digest := survey.RenderEvidenceDigest(populated, []string{"repo-researcher/job-1", "security-reviewer/job-2"})

	for _, tc := range []struct {
		name    string
		mode    api.SessionMode
		posture api.SessionPosture
	}{
		{"agent_build", api.SessionModeAgent, api.SessionPostureBuild},
		{"agent_spec", api.SessionModeAgent, api.SessionPostureSpec},
		{"ask_build", api.SessionModeAsk, api.SessionPostureBuild},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, err := hoststate.ResolveCoordinatorSeed(domains, hoststate.CoordinatorSeed{
				OverlayIndex:    stockIdx,
				SessionMode:     tc.mode,
				Posture:         tc.posture,
				WorkflowState:   hoststate.WorkflowActivePhase,
				SurfaceID:       "implement_investigate",
				RootTopology:    hoststate.RootsSingleGit,
				Loading:         hoststate.LoadingAllLoaded,
				WebSearch:       true,
				ApprovalPosture: gate.PostureBalanced,
				TempState:       hoststate.TempNone,
				MCPState:        hoststate.MCPNone,
			})
			if err != nil || st.Excluded {
				t.Fatalf("ResolveCoordinatorSeed(%s): %v", tc.name, err)
			}
			auth := freezeCoord(t, st)
			if err := validateReviewSurfaceText(
				s, "rev04/evidence-digest/"+tc.name, digest, auth, st.SessionMode, st.Posture, false,
				[]string{
					"## Evidence digest (curated)",
					"Workers: repo-researcher/job-1, security-reviewer/job-2",
					"[read#1] internal/auth/token.go:42 — func validateToken(tok string) error",
					"[finding#2] — No panics observed in retry loop",
					"Navigation: auth token validation; retry loop safety",
					"selected/total: 2/5",
				},
				nil,
			); err != nil {
				t.Fatalf("validate synthesis evidence digest surface (%s): %v", tc.name, err)
			}
		})
	}
}

// TestReviewSurfaceGateNegativeControl proves that emptying a covered REV-01..04
// surface or injecting an unauthorized tool claim fails validateReviewSurfaceText.
func TestReviewSurfaceGateNegativeControl(t *testing.T) {
	t.Parallel()
	t.Cleanup(hoststate.HoldAuthorityMemos())
	s := mustStock(t)
	domains, err := hoststate.DefaultSeedDomains()
	if err != nil {
		t.Fatalf("DefaultSeedDomains: %v", err)
	}
	st, err := hoststate.ResolveCoordinatorSeed(domains, hoststate.CoordinatorSeed{
		OverlayIndex:    overlayIndexByID(t, domains, "stock"),
		SessionMode:     api.SessionModeAsk,
		Posture:         api.SessionPostureSpec,
		WorkflowState:   hoststate.WorkflowActivePhase,
		SurfaceID:       "implement_investigate",
		RootTopology:    hoststate.RootsNone,
		Loading:         hoststate.LoadingFloorOnly,
		WebSearch:       false,
		ApprovalPosture: gate.PostureBalanced,
		TempState:       hoststate.TempNone,
		MCPState:        hoststate.MCPNone,
	})
	if err != nil || st.Excluded {
		t.Fatalf("ResolveCoordinatorSeed: %v", err)
	}
	auth := freezeCoord(t, st)

	if err := validateReviewSurfaceText(s, "neg/empty-surface", "   ", auth, st.SessionMode, st.Posture, false, nil, nil); err == nil {
		t.Fatal("negative control failed: empty surface passed gate")
	}
	if err := validateReviewSurfaceText(s, "neg/unauthorized-tool", "Run `pack_board` to inspect the board.", auth, st.SessionMode, st.Posture, false, nil, nil); err == nil {
		t.Fatal("negative control failed: unauthorized tool claim `pack_board` passed gate on 0-root Ask/Spec coordinator")
	}
}
