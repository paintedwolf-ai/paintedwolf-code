//go:build !race

package promptrender_test

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
)

type jobRecipient struct {
	label       string
	isWorker    bool
	coordState  hoststate.CoordinatorState
	workerState hoststate.WorkerState
	auth        hoststate.TurnAuthority
}

func renderJobGuidanceForRep(t *testing.T, s *promptrender.Stock, rep jobRecipient, jobs []bgprocess.JobSnapshot) []string {
	t.Helper()
	if rep.isWorker {
		block := inject.RenderCommandJobsBlock(
			t.Context(), prompts.NewInjectRenderer(s.Engine()),
			rep.auth.Reader,
			"sess-worker-job", jobs, jobClock, "worker:"+rep.workerState.AgentID,
		)
		if strings.TrimSpace(block) == "" {
			return nil
		}
		return []string{block}
	}
	wsDir := ""
	if rep.coordState.RootCount > 0 {
		wsDir = t.TempDir()
	}
	cs := rep.coordState
	overlay := cs.Overlay
	if overlay.Catalog == nil {
		overlays, err := hoststate.DiscoverPackOverlays(t.Context())
		if err != nil {
			t.Fatalf("DiscoverPackOverlays: %v", err)
		}
		overlay = overlays[0]
	}
	_, narrowed, err := hoststate.ExecutorForOverlay(
		overlay, cs.Posture, false, cs.WebSearch, cs.CommandExternalHidden, cs.MCPState,
	)
	if err != nil {
		t.Fatalf("ExecutorForOverlay(%s): %v", rep.label, err)
	}
	effCat := s.Catalog
	effSchemas := s.Schemas
	if overlay.Catalog != nil {
		effCat = overlay.Catalog
	}
	if overlay.Schemas != nil {
		effSchemas = overlay.Schemas
	}
	view := &catalogview.View{
		Catalog:      effCat,
		ToolProfiles: narrowed,
		ToolSchemas:  effSchemas,
	}
	sess := &api.Session{
		ID: "sess-coord-3way", ProjectID: "proj-3way", WorkspacePath: wsDir,
		AgentType: prompts.CoordinatorProfileID,
		Posture:   cs.Posture, Mode: cs.SessionMode,
	}
	history := []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Check current progress."}}
	runCtx := hoststate.NormalizeCoordinatorRunContext(cs, sess, history)
	pe := s.Engine()
	eng := &assembly.AssemblyEngine{}
	eng.SetDeps(assembly.AssemblyDeps{
		Prompts: pe,
		Injects: prompts.NewInjectRenderer(pe),
		TurnReader: func(ctx context.Context, _ *api.Session, _ []api.Message, _ inject.CoordinatorTurnFrame) (prompts.Reader, error) {
			if len(jobs) == 0 {
				return rep.auth.Reader, nil
			}
			promoted, err := hoststate.FreezeTurnAuthorityWithResources(ctx, cs, toolcontract.ResourcePresence{CommandJobs: true})
			return promoted.Reader, err
		},
		SessionView: func(context.Context, *api.Session) *catalogview.View { return view },
		Selection:   staticSelection{loaded: cs.Loaded},
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		CoordinatorFrame: staticCoordFrame{ctx: runCtx},
		ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
			return cs.ImplementState
		},
		EffectivePromptSurface: func(context.Context, *api.Session) (prompts.AgentPromptSurface, error) {
			return prompts.AgentPromptSurface{
				Posture:               cs.ApprovalPosture,
				CommandExternalHidden: cs.CommandExternalHidden,
				SessionScratchDir:     cs.SessionScratchDir,
			}, nil
		},
		WebSearchEnabled: func() bool { return cs.WebSearch },
		WorkspaceRoots: func(_ context.Context, s2 *api.Session) ([]map[string]any, int, string, int) {
			if s2 == nil || cs.RootCount == 0 || strings.TrimSpace(s2.WorkspacePath) == "" {
				return nil, 0, "", 0
			}
			return ensureWorkspaceTopologyDirs(s2.WorkspacePath, cs.RootCount, cs.HasGit, cs.HasAnyGitRoot)
		},
		CommandJobs: func(string) []bgprocess.JobSnapshot { return slices.Clone(jobs) },
	})
	msgs, err := eng.BuildCompletionMessages(t.Context(), sess, history, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages(%s): %v", rep.label, err)
	}
	return newlyDeliveredHostInstructions(msgs, "")
}

// Every job occurrence, on one recipient for each set of job actions, delivers
// exactly the actions the recipient can take.
func TestCommandJobGuidanceFollowsWhatItsRecipientCanDo(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	s := mustStock(t)
	coordStates, err := hoststate.CoordinatorStates(t.Context())
	if err != nil {
		t.Fatalf("CoordinatorStates: %v", err)
	}
	workerStates, err := hoststate.WorkerStates(t.Context())
	if err != nil {
		t.Fatalf("WorkerStates: %v", err)
	}

	reps := map[string]jobRecipient{}
	for _, cs := range coordStates {
		if cs.Excluded || cs.PackOverlayID != "stock" {
			continue
		}
		auth, fErr := hoststate.FreezeTurnAuthorityWithResources(t.Context(), cs, toolcontract.ResourcePresence{CommandJobs: true})
		if fErr != nil {
			t.Fatalf("FreezeTurnAuthorityWithResources(%s): %v", cs.ID, fErr)
		}
		key := promptrender.JobActionKey(auth)
		if _, exists := reps[key]; !exists {
			reps[key] = jobRecipient{
				label: cs.ID, coordState: cs, auth: auth,
			}
		}
	}
	for _, ws := range workerStates {
		if ws.Excluded || ws.Overlay.ID != "stock" {
			continue
		}
		auth, fErr := hoststate.FreezeWorkerAuthority(t.Context(), ws)
		if fErr != nil {
			t.Fatalf("FreezeWorkerAuthority(%s): %v", ws.ID, fErr)
		}
		key := promptrender.JobActionKey(auth)
		if _, exists := reps[key]; !exists {
			reps[key] = jobRecipient{
				label: ws.ID, isWorker: true, workerState: ws, auth: auth,
			}
		}
	}

	if len(reps) == 0 {
		t.Fatal("no stock recipient state")
	}
	for _, key := range slices.Sorted(maps.Keys(reps)) {
		rep := reps[key]
		for _, occ := range []jobOccKind{occRunning, occExitedOnly, occNoJob} {
			jobs := fixedJobSnapshots(occ, jobClock)
			blocks := renderJobGuidanceForRep(t, s, rep, jobs)
			if err := verifyJobGuidanceActions(blocks, jobs, rep.auth); err != nil {
				t.Errorf("%s on %s (%s): %v", occ, key, rep.label, err)
			}
		}
	}
}
