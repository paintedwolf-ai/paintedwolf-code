package promptrender_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/capability"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
)

type noopNudgeFormatter struct{}

func (noopNudgeFormatter) FormatNudge(_ context.Context, code string, _ map[string]any) (string, error) {
	return code, nil
}

type staticCoordFrame struct{ ctx api.CoordinatorRunContext }

func (f staticCoordFrame) BuildCoordinatorTurnFrame(context.Context, string, *api.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{RunContext: f.ctx}, nil
}

type staticSelection struct {
	loaded map[string]bool
}

func (s staticSelection) LoadedTools(string) map[string]bool {
	out := make(map[string]bool, len(s.loaded))
	for k, v := range s.loaded {
		out[k] = v
	}
	return out
}

func (staticSelection) FullCatalog(string) bool { return false }

func ensureWorkspaceTopologyDirs(baseDir string, rootCount int, primaryGit, anyGit bool) ([]map[string]any, int, string, int) {
	if rootCount <= 0 || strings.TrimSpace(baseDir) == "" {
		return nil, 0, "", 0
	}
	gitDir := filepath.Join(baseDir, "git-root")
	nonGitDir := filepath.Join(baseDir, "nongit-root")
	secAlt := filepath.Join(baseDir, "nongit-sec")
	for _, dir := range []string{filepath.Join(gitDir, ".git"), nonGitDir, secAlt} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, 0, "", 0
		}
	}

	primaryPath := nonGitDir
	if primaryGit {
		primaryPath = gitDir
	}
	roots := []map[string]any{{
		"label":      "main",
		"path":       primaryPath,
		"is_primary": true,
		"is_active":  true,
		"has_git":    primaryGit,
	}}
	if rootCount > 1 {
		secGit := anyGit && !primaryGit
		var secPath string
		if secGit {
			secPath = gitDir
		} else {
			secPath = secAlt
		}
		roots = append(roots, map[string]any{
			"label":      "secondary",
			"path":       secPath,
			"is_primary": false,
			"is_active":  false,
			"has_git":    secGit,
		})
	}
	return roots, len(roots), primaryPath, 0
}

func loadedSetFromOffered(offered []string) map[string]bool {
	m := make(map[string]bool, len(offered))
	for _, name := range offered {
		m[name] = true
	}
	return m
}

func buildRecipientEngine(
	s *promptrender.Stock,
	runCtx api.CoordinatorRunContext,
	auth hoststate.TurnAuthority,
	hasGit bool,
	jobs []bgprocess.JobSnapshot,
) *assembly.AssemblyEngine {
	pe := s.Engine()
	deps := assembly.AssemblyDeps{
		Prompts: pe,
		Injects: prompts.NewInjectRenderer(pe),
		TurnReader: func(context.Context, *api.Session, []api.Message, inject.CoordinatorTurnFrame) (prompts.Reader, error) {
			return auth.Reader, nil
		},
		Limits:           func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		CoordinatorFrame: staticCoordFrame{ctx: runCtx},
		Selection:        staticSelection{loaded: loadedSetFromOffered(auth.Offered)},
		WebSearchEnabled: func() bool { return true },
		WorkspaceRoots: func(_ context.Context, sess *api.Session) ([]map[string]any, int, string, int, error) {
			if sess == nil || strings.TrimSpace(sess.WorkspacePath) == "" {
				return nil, 0, "", 0, nil
			}
			rows, count, active, omitted := ensureWorkspaceTopologyDirs(sess.WorkspacePath, 1, hasGit, hasGit)
			return rows, count, active, omitted, nil
		},
		CommandJobs: func(string) []bgprocess.JobSnapshot { return slices.Clone(jobs) },
	}
	eng := &assembly.AssemblyEngine{}
	eng.SetDeps(deps)
	return eng
}

// newlyDeliveredHostInstructions extracts only host-authored system/inject blocks
// and target-turn rejected tool guidance, excluding user content, assistant
// messages, earlier historical observations, and tool schema listings.
func newlyDeliveredHostInstructions(msgs []api.Message, targetRejectID string) []string {
	isHost := func(origin api.MessageOrigin, authority api.ContentAuthority) bool {
		return origin == api.MessageOriginHost || authority == api.ContentAuthoritySystem || authority == api.ContentAuthorityDeveloper
	}
	var out []string
	for _, m := range msgs {
		if m.ID == targetRejectID && m.ToolResult != nil && m.ToolResult.Outcome == api.ToolResultOutcomeRejected {
			out = append(out, m.Content)
			continue
		}
		if len(m.ContentParts) > 0 {
			for _, part := range m.ContentParts {
				if isHost(part.Origin, part.Authority) {
					out = append(out, part.Content)
				}
			}
			continue
		}
		if m.Role == api.MessageRoleSystem || isHost(m.Origin, m.Authority) {
			out = append(out, m.Content)
		}
	}
	return out
}

func parsedCallsForTool(cat *toolvocab.Catalog, blocks []string, wantTool string) []toolvocabtest.CallExample {
	var out []toolvocabtest.CallExample
	for _, b := range blocks {
		for _, ex := range toolvocabtest.ParseCallExamples(cat, b) {
			if ex.Tool == wantTool {
				out = append(out, ex)
			}
		}
	}
	return out
}

// The standing system prompt leads every coordinator request and stays pinned,
// on a sparse held-host turn and on a broad turn with a live job.
func TestCoordinatorStandingPromptLeadsAndIsPinned(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	s := mustStock(t)
	coordStates, err := hoststate.CoordinatorStates(t.Context())
	if err != nil {
		t.Fatalf("CoordinatorStates: %v", err)
	}
	wsDir := filepath.Join(t.TempDir(), "project")

	sparseSt := pickCoordState(t, coordStates, func(c hoststate.CoordinatorState) bool {
		return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
			c.TurnProfile.SurfaceID == "await_host" && c.Loading == hoststate.LoadingFloorOnly &&
			c.RootTopology == hoststate.RootsSingleGit
	})
	broadSt := pickCoordState(t, coordStates, func(c hoststate.CoordinatorState) bool {
		return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
			c.TurnProfile.SurfaceID == "implement_investigate" && c.Loading == hoststate.LoadingAllLoaded &&
			c.RootTopology == hoststate.RootsSingleGit
	})
	for _, tc := range []struct {
		st     hoststate.CoordinatorState
		runCtx api.CoordinatorRunContext
		jobs   []bgprocess.JobSnapshot
	}{
		{sparseSt, api.CoordinatorRunContext{
			RunID: "run-1", WorkflowID: "implement", CurrentPhase: "await_host",
			PhaseCoordinatorSurface: "await_host", PhaseHostHeld: true,
		}, nil},
		{broadSt, api.CoordinatorRunContext{
			RunID: "run-2", WorkflowID: "implement", CurrentPhase: "work",
			PhaseCoordinatorSurface: "implement_investigate", AllowedAgents: spawn.AmbientAllowedAgents(),
		}, fixedJobSnapshots(occRunning, jobClock)},
	} {
		auth, err := hoststate.FreezeTurnAuthority(t.Context(), tc.st)
		if err != nil {
			t.Fatalf("FreezeTurnAuthority(%s): %v", tc.st.ID, err)
		}
		eng := buildRecipientEngine(s, tc.runCtx, auth, true, tc.jobs)
		sess := &api.Session{ID: "standing-" + tc.st.ID, AgentType: orchestration.ProfileCoordinator, Mode: api.SessionModeAgent, Posture: api.SessionPostureBuild, WorkspacePath: wsDir}
		eng.BeginPromptTurn(sess.ID, "")
		history := []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Check status."}}
		msgs, err := eng.BuildCompletionMessages(t.Context(), sess, history, nil)
		if err != nil {
			t.Fatalf("BuildCompletionMessages(%s): %v", tc.st.ID, err)
		}
		if len(msgs) < 2 || msgs[0].Role != api.MessageRoleSystem || !msgs[0].ContextPinned {
			t.Fatalf("%s: standing system prompt is not first and pinned", tc.st.ID)
		}
		wantStanding := renderExpectedCoordinatorStandingPrompt(t, s, tc.st, tc.runCtx, sess, history, auth, wsDir)
		if strings.TrimSpace(wantStanding) == "" {
			t.Fatalf("%s: expected standing prompt rendered empty", tc.st.ID)
		}
		// BuildCompletionMessages prepends the host security notice onto msgs[0]
		// via transcript.ProjectFor; the standing prompt for this reader must
		// appear verbatim as the body after that notice.
		if !strings.HasSuffix(msgs[0].Content, wantStanding) {
			t.Fatalf("%s: first pinned system message does not contain the rendered standing prompt for reader verbatim (got %d bytes, want suffix %d bytes)",
				tc.st.ID, len(msgs[0].Content), len(wantStanding))
		}
		prefix := strings.TrimSpace(strings.TrimSuffix(msgs[0].Content, wantStanding))
		if prefix != "" && !strings.HasPrefix(prefix, "Host security:") {
			t.Fatalf("%s: unexpected prefix before standing prompt: %q", tc.st.ID, prefix)
		}
		if viols := promptrender.EvaluateClaimsForTest(s, "standing ("+tc.st.ID+")", msgs[0].Content, auth, api.SessionModeAgent, api.SessionPostureBuild, toolvocabtest.SubjectSelfNow(), true); len(viols) != 0 {
			t.Fatalf("%s standing system prompt claim violations: %v", tc.st.ID, viols)
		}
	}
}

func renderExpectedCoordinatorStandingPrompt(
	t *testing.T,
	s *promptrender.Stock,
	st hoststate.CoordinatorState,
	runCtx api.CoordinatorRunContext,
	sess *api.Session,
	history []api.Message,
	auth hoststate.TurnAuthority,
	wsDir string,
) string {
	t.Helper()
	pe := s.Engine()
	occ := map[string]any{
		"project_dir":    wsDir,
		"skills_heading": "##",
	}
	roots, rootCount, activePath, omitted := ensureWorkspaceTopologyDirs(wsDir, 1, true, true)
	occ["workspace_roots"] = roots
	occ["workspace_roots_omitted_count"] = omitted
	if activePath != "" {
		occ["project_dir"] = activePath
	}

	declared := runCtx.AllowedAgents
	if len(declared) == 0 {
		declared = spawn.AmbientAllowedAgents()
	}
	roster := inject.ResolveAgentRoster(st.TurnProfile.SurfaceID, declared, rootCount, false, true)
	if err := capability.MergeForTurn(occ, auth.Reader, roster.Effective); err != nil {
		t.Fatalf("capability.MergeForTurn(%s): %v", st.ID, err)
	}
	transition := prompts.ExecutionModePromptTransition{
		DirectWorkReturns: surface.DirectWorkReturns(surface.FlowTable{}, runCtx, history, surface.ImplementSessionState{}, sess),
	}
	if err := prompts.MergeCoordinatorPromptVars(st.TurnProfile.SurfaceID, transition, "", occ); err != nil {
		t.Fatalf("prompts.MergeCoordinatorPromptVars(%s): %v", st.ID, err)
	}
	for k, v := range spawn.PolicyTemplateVars() {
		if _, exists := occ[k]; !exists {
			occ[k] = v
		}
	}
	surfaceVars, err := prompts.Vars(auth.Reader, occ)
	if err != nil {
		t.Fatalf("prompts.Vars(%s): %v", st.ID, err)
	}
	catalog, err := prompts.UnitCatalogForEngine(pe)
	if err != nil {
		t.Fatalf("prompts.UnitCatalogForEngine(%s): %v", st.ID, err)
	}
	blocks, err := prompts.RenderUnitSlots(t.Context(), prompts.UnitRendererFor(pe), catalog, auth.Reader.Selection(), surfaceVars)
	if err != nil {
		t.Fatalf("prompts.RenderUnitSlots(%s): %v", st.ID, err)
	}
	prompts.MergeUnitVars(surfaceVars, blocks)
	var parts []string
	refs := []string{surface.CoordinatorCoreTemplate}
	for _, modeRef := range st.TurnProfile.ModeRefs {
		refs = append(refs, surface.ModeTemplateRef(modeRef))
	}
	if st.TurnProfile.SurfaceTemplate != "" {
		refs = append(refs, st.TurnProfile.SurfaceTemplate)
	}
	for _, ref := range refs {
		chunk, err := pe.Render(t.Context(), ref, surfaceVars)
		if err != nil {
			t.Fatalf("pe.Render(%s, %q): %v", st.ID, ref, err)
		}
		if trimmed := strings.TrimSpace(chunk); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, "\n\n")
}
