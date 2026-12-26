package assembly

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil/prompttest"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/pkg/api"
)

type prefixStabilityCoordCtx struct{ ctx api.CoordinatorRunContext }

func (s prefixStabilityCoordCtx) BuildCoordinatorTurnFrame(_ context.Context, _ string, _ *api.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{RunContext: s.ctx}, nil
}

func prefixStabilityEngine(t *testing.T) *AssemblyEngine {
	t.Helper()
	root := testpath.ModuleRoot()
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	deps := AssemblyDeps{
		Prompts: pe,
		Injects: prompts.NewInjectRenderer(pe),
		Limits:  func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		CoordinatorFrame: prefixStabilityCoordCtx{ctx: api.CoordinatorRunContext{
			WorkflowID:    "implement",
			CurrentPhase:  "work",
			AllowedAgents: spawn.AmbientAllowedAgents(),
		}},
		WorkspaceRoots: prefixStabilityWorkspaceRoots(),
	}
	eng := &AssemblyEngine{}
	eng.SetDeps(withListedTurnReader(deps, prompttest.CoordinatorTools))
	return eng
}

func prefixStabilityWorkspaceRoots() WorkspaceRootsLoader {
	return func(_ context.Context, sess *api.Session) ([]map[string]any, int, string, int, error) {
		if sess == nil || strings.TrimSpace(sess.WorkspacePath) == "" {
			return nil, 0, "", 0, nil
		}
		path := sess.WorkspacePath
		return []map[string]any{{
			"label":      "main",
			"path":       path,
			"is_primary": true,
			"is_active":  true,
		}}, 1, path, 0, nil
	}
}

func TestPromptCacheStableBlockByteIdenticalAcrossTurns(t *testing.T) {
	eng := prefixStabilityEngine(t)
	sess := &api.Session{
		ID:            "prefix-stable",
		Posture:       api.SessionPostureBuild,
		AgentType:     orchestration.ProfileCoordinator,
		WorkspacePath: t.TempDir(),
	}
	ctx := context.Background()
	eng.BeginPromptTurn(sess.ID, "")
	eng.SetTurnSurfaceID(sess.ID, "implement_dispatch")
	if _, err := eng.BuildCompletionMessages(ctx, sess, nil, nil); err != nil {
		t.Fatalf("turn 1 BuildCompletionMessages: %v", err)
	}
	turn1 := eng.Cache().LoadTurn(sess.ID)
	stable1 := turn1.StablePrompt
	key1 := turn1.StablePromptKey
	if stable1 == "" || key1 == "" {
		t.Fatal("turn 1 must render and key stable prompt")
	}

	turn := eng.Cache().LoadTurn(sess.ID)
	turn.Iteration = 1
	if _, err := eng.BuildCompletionMessages(ctx, sess, nil, nil); err != nil {
		t.Fatalf("turn 2 BuildCompletionMessages: %v", err)
	}
	turn2 := eng.Cache().LoadTurn(sess.ID)
	if turn2.StablePrompt != stable1 {
		t.Fatalf("stable bytes changed turn-to-turn:\nfirst=%q\nsecond=%q", stable1, turn2.StablePrompt)
	}
	if turn2.StablePromptKey != key1 {
		t.Fatalf("stable key changed turn-to-turn: %q -> %q", key1, turn2.StablePromptKey)
	}
}

func TestPromptCacheStableKeyChangesOnStableInput(t *testing.T) {
	eng := prefixStabilityEngine(t)
	dir := t.TempDir()
	ctx := context.Background()
	sess := &api.Session{
		ID:            "prefix-key-flip",
		Posture:       api.SessionPostureBuild,
		AgentType:     orchestration.ProfileCoordinator,
		WorkspacePath: dir,
	}
	eng.BeginPromptTurn(sess.ID, "")
	eng.SetTurnSurfaceID(sess.ID, "implement_dispatch")
	if _, err := eng.BuildCompletionMessages(ctx, sess, nil, nil); err != nil {
		t.Fatalf("build: %v", err)
	}
	keyBuild := eng.Cache().LoadTurn(sess.ID).StablePromptKey

	sess.Posture = api.SessionPostureSpec
	turn := eng.Cache().LoadTurn(sess.ID)
	turn.Iteration = 0
	eng.SetTurnSurfaceID(sess.ID, "implement_dispatch")
	if _, err := eng.BuildCompletionMessages(ctx, sess, nil, nil); err != nil {
		t.Fatalf("build after posture change: %v", err)
	}
	keySpec := eng.Cache().LoadTurn(sess.ID).StablePromptKey
	if keyBuild == keySpec {
		t.Fatalf("stable key must change when posture changes: %q", keyBuild)
	}
}

func TestPromptTurnReadsWorkspaceRootsOnce(t *testing.T) {
	eng := prefixStabilityEngine(t)
	deps := eng.deps()
	reads := 0
	base := deps.WorkspaceRoots
	deps.WorkspaceRoots = func(ctx context.Context, sess *api.Session) ([]map[string]any, int, string, int, error) {
		reads++
		return base(ctx, sess)
	}
	eng.SetDeps(withTestTurnReader(deps))
	sess := &api.Session{
		ID: "single-root-snapshot", Posture: api.SessionPostureBuild,
		AgentType: orchestration.ProfileCoordinator, WorkspacePath: t.TempDir(),
	}
	eng.BeginPromptTurn(sess.ID, "")
	eng.SetTurnSurfaceID(sess.ID, "implement_dispatch")
	if _, err := eng.BuildCompletionMessages(context.Background(), sess, nil, nil); err != nil {
		t.Fatalf("BuildCompletionMessages: %v", err)
	}
	if reads != 1 {
		t.Fatalf("workspace roots loaded %d times, want one immutable turn snapshot", reads)
	}
}

func TestBuildCompletionMessagesFailsWhenWorkspaceRootsUnreadableOnceAndRecovers(t *testing.T) {
	eng := prefixStabilityEngine(t)
	deps := eng.deps()
	base := deps.WorkspaceRoots
	readErr := errors.New("project unreadable during turn assembly")
	failedOnce := false
	deps.WorkspaceRoots = func(ctx context.Context, sess *api.Session) ([]map[string]any, int, string, int, error) {
		if sess != nil && sess.ProjectID != "" && !failedOnce {
			failedOnce = true
			return nil, 0, "", 0, readErr
		}
		return base(ctx, sess)
	}
	eng.SetDeps(withTestTurnReader(deps))

	rootDir := t.TempDir()
	sess := &api.Session{
		ID: "fail-once-roots", ProjectID: "proj-1", Posture: api.SessionPostureBuild,
		AgentType: orchestration.ProfileCoordinator, WorkspacePath: rootDir,
	}
	eng.BeginPromptTurn(sess.ID, "")
	eng.SetTurnSurfaceID(sess.ID, "implement_dispatch")
	if msgs, err := eng.BuildCompletionMessages(context.Background(), sess, nil, nil); !errors.Is(err, readErr) || len(msgs) != 0 {
		t.Fatalf("first BuildCompletionMessages = (%d msgs, %v), want (0, %v)", len(msgs), err, readErr)
	}

	eng.BeginPromptTurn(sess.ID, "")
	eng.SetTurnSurfaceID(sess.ID, "implement_dispatch")
	msgs, err := eng.BuildCompletionMessages(context.Background(), sess, nil, nil)
	if err != nil {
		t.Fatalf("second BuildCompletionMessages: %v", err)
	}
	var joined strings.Builder
	for _, msg := range msgs {
		joined.WriteString(msg.Content)
	}
	if len(msgs) == 0 || strings.Contains(joined.String(), "Attach a folder") {
		t.Fatalf("second BuildCompletionMessages produced rootless prompt despite workspace root")
	}

	// A chat that genuinely has no project still assembles as before.
	noProj := &api.Session{
		ID: "no-project-chat", Posture: api.SessionPostureBuild,
		AgentType: orchestration.ProfileCoordinator,
	}
	eng.BeginPromptTurn(noProj.ID, "")
	noProjMsgs, err := eng.BuildCompletionMessages(context.Background(), noProj, nil, nil)
	if err != nil || len(noProjMsgs) == 0 {
		t.Fatalf("no-project BuildCompletionMessages = (%d msgs, %v), want non-empty prompt and nil err", len(noProjMsgs), err)
	}
	var noProjJoined strings.Builder
	for _, msg := range noProjMsgs {
		noProjJoined.WriteString(msg.Content)
	}
	if !strings.Contains(noProjJoined.String(), "Attach a folder") {
		t.Fatalf("no-project BuildCompletionMessages missing rootless guidance")
	}
}

func TestPromptCacheStableKeyChangesWithEffectiveCapabilitySurface(t *testing.T) {
	eng := prefixStabilityEngine(t)
	surface := prompts.AgentPromptSurface{
		HostResources: []prompts.AgentHostResourceView{{
			ID: "local-db", Label: "Local database", Status: "available", Access: "ask", Guidance: "advertise",
		}},
		Fingerprint: "ask-surface",
	}
	deps := eng.deps()
	deps.EffectivePromptSurface = func(context.Context, *api.Session) (prompts.AgentPromptSurface, error) {
		return surface, nil
	}
	eng.SetDeps(withTestTurnReader(deps))
	sess := &api.Session{
		ID: "prefix-capability-flip", Posture: api.SessionPostureBuild,
		AgentType: orchestration.ProfileCoordinator, WorkspacePath: t.TempDir(),
	}
	ctx := context.Background()
	eng.BeginPromptTurn(sess.ID, "")
	eng.SetTurnSurfaceID(sess.ID, "implement_dispatch")
	if _, err := eng.BuildCompletionMessages(ctx, sess, nil, nil); err != nil {
		t.Fatalf("build ask surface: %v", err)
	}
	first := eng.Cache().LoadTurn(sess.ID)
	const askRow = "local-db ask (ask)"
	if !strings.Contains(first.StablePrompt, askRow) {
		t.Fatalf("stable prompt does not show host resource access %q", askRow)
	}
	firstKey := first.StablePromptKey

	surface.HostResources[0].Access = "deny"
	surface.Fingerprint = "deny-surface"
	first.Iteration = 0
	if _, err := eng.BuildCompletionMessages(ctx, sess, nil, nil); err != nil {
		t.Fatalf("build deny surface: %v", err)
	}
	second := eng.Cache().LoadTurn(sess.ID)
	if second.StablePromptKey == firstKey {
		t.Fatalf("effective policy change reused stable prompt key %q", firstKey)
	}
	if !strings.Contains(second.StablePrompt, "local-db deny (blocked)") || strings.Contains(second.StablePrompt, askRow) {
		t.Fatal("stable prompt did not replace the prior host resource access with deny (blocked)")
	}
}

func TestStandingPromptInputsKeyDerivationCoversEveryField(t *testing.T) {
	base := standingPromptInputs{
		PromptRevision: "rev-1",
		Profile: standingProfileInputs{
			SurfaceID:       "surf-1",
			SurfaceTemplate: "tmpl-1",
			ModeRefs:        []string{"mode-1"},
		},
		Vars:             map[string]any{"v1": "val1"},
		RootCount:        1,
		EffectiveAgents:  []string{"agent-1"},
		WebSearchEnabled: true,
		LoadedTools:      []string{"tool-1"},
		ExecutionMode:    "mode-1",
		VerifyCommand:    "verify-cmd",
	}
	baseKey, err := base.cacheKey()
	if err != nil {
		t.Fatalf("base.cacheKey: %v", err)
	}

	mutateCases := []struct {
		field  string
		mutate func(*standingPromptInputs)
	}{
		{"PromptRevision", func(in *standingPromptInputs) { in.PromptRevision = "rev-2" }},
		{"Profile.SurfaceID", func(in *standingPromptInputs) { in.Profile.SurfaceID = "surf-2" }},
		{"Profile.SurfaceTemplate", func(in *standingPromptInputs) { in.Profile.SurfaceTemplate = "tmpl-2" }},
		{"Profile.ModeRefs", func(in *standingPromptInputs) { in.Profile.ModeRefs = []string{"mode-2"} }},
		{"Vars", func(in *standingPromptInputs) { in.Vars = map[string]any{"v1": "val2"} }},
		{"RootCount", func(in *standingPromptInputs) { in.RootCount = 2 }},
		{"EffectiveAgents", func(in *standingPromptInputs) { in.EffectiveAgents = []string{"agent-2"} }},
		{"WebSearchEnabled", func(in *standingPromptInputs) { in.WebSearchEnabled = false }},
		{"LoadedTools", func(in *standingPromptInputs) { in.LoadedTools = []string{"tool-2"} }},
		{"ExecutionMode", func(in *standingPromptInputs) { in.ExecutionMode = "mode-2" }},
		{"VerifyCommand", func(in *standingPromptInputs) { in.VerifyCommand = "verify-cmd-2" }},
	}

	for _, mc := range mutateCases {
		t.Run(mc.field, func(t *testing.T) {
			mutated := base
			mutated.Profile.ModeRefs = append([]string(nil), base.Profile.ModeRefs...)
			mutated.Vars = map[string]any{"v1": "val1"}
			mutated.EffectiveAgents = append([]string(nil), base.EffectiveAgents...)
			mutated.LoadedTools = append([]string(nil), base.LoadedTools...)

			mc.mutate(&mutated)
			mutKey, err := mutated.cacheKey()
			if err != nil {
				t.Fatalf("cacheKey: %v", err)
			}
			if mutKey == baseKey {
				t.Fatalf("mutating field %s produced identical cache key %q", mc.field, mutKey)
			}
		})
	}
}

type prefixStabilityMutableCoordCtx struct {
	base          inject.CoordinatorTurnFrameSource
	evidenceGates *[]string
}

func (s prefixStabilityMutableCoordCtx) BuildCoordinatorTurnFrame(ctx context.Context, sessionID string, sess *api.Session) (inject.CoordinatorTurnFrame, error) {
	frame, err := s.base.BuildCoordinatorTurnFrame(ctx, sessionID, sess)
	if err != nil {
		return frame, err
	}
	if s.evidenceGates != nil && len(*s.evidenceGates) > 0 {
		frame.EvidenceRequirements = *s.evidenceGates
	}
	return frame, nil
}

func TestPromptCacheMidTurnGateFlipsPreservePrefixCache(t *testing.T) {
	eng := prefixStabilityEngine(t)
	var (
		missingProgress bool
		roster          []map[string]any
		evidenceGates   []string
	)
	deps := eng.deps()
	deps.ImplementSessionState = func(context.Context, *api.Session) surface.ImplementSessionState {
		return surface.ImplementSessionState{
			WrapupGatesLoaded: true,
			ProgressMissing:   missingProgress,
		}
	}
	deps.Workers.Roster = func(context.Context, string) ([]map[string]any, int, error) { return roster, 0, nil }
	deps.CoordinatorFrame = prefixStabilityMutableCoordCtx{
		base:          deps.CoordinatorFrame,
		evidenceGates: &evidenceGates,
	}
	eng.SetDeps(withTestTurnReader(deps))

	sess := &api.Session{
		ID:            "prefix-gate-flips",
		Posture:       api.SessionPostureBuild,
		AgentType:     orchestration.ProfileCoordinator,
		WorkspacePath: t.TempDir(),
	}
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "implement feature"},
	}

	eng.BeginPromptTurn(sess.ID, "")
	eng.SetTurnSurfaceID(sess.ID, "implement_dispatch")
	var firstStandingContent string
	var firstStandingKey string
	firstStandingMarkIdx := -1
	firstHistoryMarkIdx := -1

	type testCase struct {
		name            string
		missingProgress bool
		roster          bool
		verifyRequired  bool
	}
	cases := []testCase{
		{name: "baseline", missingProgress: false},
		{name: "progress_missing", missingProgress: true},
		{name: "worker_delivered", roster: true},
		{name: "verify_required", verifyRequired: true},
		{name: "all_active", missingProgress: true, roster: true, verifyRequired: true},
		{name: "return_to_baseline", missingProgress: false},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			missingProgress = tc.missingProgress
			roster = nil
			if tc.roster {
				roster = []map[string]any{{"name": "roster-worker", "agent": "implementer", "state": "delivered", "result_handle": "result-roster-1"}}
			}
			if tc.verifyRequired {
				evidenceGates = []string{"verify"}
			} else {
				evidenceGates = nil
			}

			eng.Cache().LoadTurn(sess.ID).Iteration = i
			out, err := eng.BuildCompletionMessages(t.Context(), sess, history, nil)
			if err != nil {
				t.Fatalf("BuildCompletionMessages: %v", err)
			}
			turn := eng.Cache().LoadTurn(sess.ID)

			standingIdx := -1
			historyIdx := -1
			for idx, m := range out {
				if m.PromptCacheBreakpoint == api.PromptCacheTierStanding {
					standingIdx = idx
				}
				if m.PromptCacheBreakpoint == api.PromptCacheTierHistory {
					historyIdx = idx
				}
			}

			if i == 0 {
				firstStandingContent = out[0].Content
				firstStandingKey = turn.StablePromptKey
				firstStandingMarkIdx = standingIdx
				firstHistoryMarkIdx = historyIdx
			} else {
				if out[0].Content != firstStandingContent {
					t.Fatalf("standing content mutated across mid-turn gate flips:\ngot=%q\nwant=%q", out[0].Content, firstStandingContent)
				}
				if turn.StablePromptKey != firstStandingKey {
					t.Fatalf("standing key mutated across mid-turn gate flips: %q != %q", turn.StablePromptKey, firstStandingKey)
				}
				if standingIdx != firstStandingMarkIdx {
					t.Fatalf("standing mark row changed: %d != %d", standingIdx, firstStandingMarkIdx)
				}
				if historyIdx != firstHistoryMarkIdx {
					t.Fatalf("history mark row changed: %d != %d", historyIdx, firstHistoryMarkIdx)
				}
			}

			var turnStateBlock string
			for idx := historyIdx + 1; idx < len(out); idx++ {
				content := out[idx].Content
				if strings.Contains(content, "No progress rows are stored") ||
					strings.Contains(content, "`roster-worker`") ||
					strings.Contains(content, "test-evidence gate") {
					turnStateBlock = content
					break
				}
			}

			if tc.missingProgress && !strings.Contains(turnStateBlock, "No progress rows are stored") {
				t.Fatalf("expected missing-progress warning in turn-state block: %q", turnStateBlock)
			}
			if tc.roster && !strings.Contains(turnStateBlock, "`result-roster-1`") {
				t.Fatalf("expected the roster's result handle in turn-state block: %q", turnStateBlock)
			}
			if tc.verifyRequired && !strings.Contains(turnStateBlock, "test-evidence gate") {
				t.Fatalf("expected test-evidence gate in turn-state block: %q", turnStateBlock)
			}
		})
	}
}

func TestPromptCacheVolatileChangeDoesNotAlterStableBytes(t *testing.T) {
	eng := prefixStabilityEngine(t)
	sess := &api.Session{
		ID:            "prefix-volatile",
		Posture:       api.SessionPostureBuild,
		AgentType:     orchestration.ProfileCoordinator,
		WorkspacePath: t.TempDir(),
	}
	ctx := context.Background()
	eng.BeginPromptTurn(sess.ID, "")
	eng.SetTurnSurfaceID(sess.ID, "implement_dispatch")
	msgs1, err := eng.BuildCompletionMessages(ctx, sess, nil, nil)
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	stable1 := eng.Cache().LoadTurn(sess.ID).StablePrompt
	runCtx1 := countCoordinatorRunContextBlocks(msgs1)

	turn := eng.Cache().LoadTurn(sess.ID)
	turn.Iteration = 1
	msgs2, err := eng.BuildCompletionMessages(ctx, sess, nil, nil)
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	stable2 := eng.Cache().LoadTurn(sess.ID).StablePrompt
	runCtx2 := countCoordinatorRunContextBlocks(msgs2)
	if runCtx1 != 1 || runCtx2 != 1 {
		t.Fatalf("each request needs the current workflow context: %d -> %d", runCtx1, runCtx2)
	}
	if stable2 != stable1 {
		t.Fatalf("volatile-only turn change must not alter stable bytes")
	}
}

func countCoordinatorRunContextBlocks(msgs []api.Message) int {
	n := 0
	for _, m := range msgs {
		if strings.Contains(m.Content, inject.ActiveWorkflowInjectSentinel) {
			n++
		}
	}
	return n
}
