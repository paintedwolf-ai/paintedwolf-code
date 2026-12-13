package promptrender_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
)

func firstRestrictedTestPath(t *testing.T) string {
	t.Helper()
	for _, p := range append(confine.CurrentControlPlane().Tops, confine.KeyMaterialWritePaths()...) {
		if p != "" && confine.PathObservationRestricted(p) {
			return p
		}
	}
	t.Fatal("expected at least one restricted path from confine.CurrentControlPlane().Tops or KeyMaterialWritePaths()")
	return ""
}

// TestCoordinatorWorkspaceRootAxesWitnesses exercises coordinator standing
// prompt rendering across workspace_root_count (0, 1, 2, >MaxCollectionItems),
// restricted-path (requires_exact_approval), and spaces-in-label branches
// through production prompts.MergeWorkspaceRootsVars and hoststate authorities.
func TestCoordinatorWorkspaceRootAxesWitnesses(t *testing.T) {
	t.Parallel()
	t.Cleanup(hoststate.HoldAuthorityMemos())
	s := mustStock(t)
	states, err := hoststate.CoordinatorStates(t.Context())
	if err != nil {
		t.Fatalf("CoordinatorStates: %v", err)
	}

	restrictedPath := firstRestrictedTestPath(t)

	baseOne := pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
		return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
			c.TurnProfile.SurfaceID == "implement_investigate" && c.Loading == hoststate.LoadingAllLoaded &&
			c.RootTopology == hoststate.RootsSingleGit
	})
	baseZeroWebOn := pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
		return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
			c.Loading == hoststate.LoadingAllLoaded && c.RootTopology == hoststate.RootsNone && c.WebSearch
	})
	baseZeroWebOff := pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
		return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
			c.Loading == hoststate.LoadingAllLoaded && c.RootTopology == hoststate.RootsNone && !c.WebSearch
	})

	overflowRoots := make([]hoststate.RootSpec, pongoplain.MaxCollectionItems+3)
	for i := range overflowRoots {
		overflowRoots[i] = hoststate.RootSpec{
			Ref: projectroot.RootRef{
				ID:        fmt.Sprintf("ov-%d", i),
				Label:     fmt.Sprintf("workspace %d", i),
				Variable:  fmt.Sprintf("workspace_%d", i),
				Path:      fmt.Sprintf("/abs/workspace-%d", i),
				IsPrimary: i == 0,
			},
			HasGit: i == 0,
		}
	}

	withRoots := func(base hoststate.CoordinatorState, roots []hoststate.RootSpec) hoststate.CoordinatorState {
		st := base
		st.Roots = roots
		st.RootCount = len(roots)
		st.HasGit = len(roots) > 0 && roots[0].HasGit
		st.HasAnyGitRoot = false
		for _, r := range roots {
			if r.HasGit {
				st.HasAnyGitRoot = true
				break
			}
		}
		return st
	}

	cases := []struct {
		name           string
		st             hoststate.CoordinatorState
		wantSubstrs    []string
		forbidSubstrs  []string
		wantProjectDir bool
	}{
		{
			name:          "root_count_0_web_on",
			st:            baseZeroWebOn,
			wantSubstrs:   []string{"No folder is attached.", "and web research"},
			forbidSubstrs: []string{"Workspace folders:"},
		},
		{
			name:          "root_count_0_web_off",
			st:            baseZeroWebOff,
			wantSubstrs:   []string{"No folder is attached."},
			forbidSubstrs: []string{"and web research", "Workspace folders:"},
		},
		{
			name: "root_count_1_standard",
			st: withRoots(baseOne, []hoststate.RootSpec{
				{Ref: projectroot.RootRef{ID: "r1", Label: "repo", Variable: "repo", Path: "/abs/repo", IsPrimary: true}, HasGit: true},
			}),
			wantSubstrs:    []string{"Workspace folders:", "• $repo", "(session folder)"},
			forbidSubstrs:  []string{"requires approval", "additional folders are omitted"},
			wantProjectDir: true,
		},
		{
			name: "root_count_1_restricted_active",
			st: withRoots(baseOne, []hoststate.RootSpec{
				{Ref: projectroot.RootRef{ID: "r1", Label: "ssh keys", Variable: "ssh_keys", Path: restrictedPath, IsPrimary: true}, HasGit: false},
			}),
			wantSubstrs:    []string{"Workspace folders:", "• $ssh_keys — ssh keys (session folder) (exact item access requires approval)"},
			forbidSubstrs:  []string{restrictedPath, `cat "$`},
			wantProjectDir: false,
		},
		{
			name: "root_count_2_spaces_and_restricted_secondary",
			st: withRoots(baseOne, []hoststate.RootSpec{
				{Ref: projectroot.RootRef{ID: "r1", Label: "client app", Variable: "client_app", Path: "/abs/client-app", IsPrimary: true}, HasGit: true},
				{Ref: projectroot.RootRef{ID: "r2", Label: "secret store", Variable: "secret_store", Path: restrictedPath}, HasGit: false},
			}),
			wantSubstrs:    []string{"• $client_app — client app", "(session folder)", "• $secret_store — secret store (exact item access requires approval)"},
			forbidSubstrs:  []string{restrictedPath, "additional folders are omitted"},
			wantProjectDir: true,
		},
		{
			name:           "root_count_exceeds_max_collection_items",
			st:             withRoots(baseOne, overflowRoots),
			wantSubstrs:    []string{"Workspace folders:", "• $workspace_0 — workspace 0", "3 additional folders are omitted from this prompt view", `cat "$workspace_1/file"`},
			forbidSubstrs:  []string{fmt.Sprintf("$workspace_%d", pongoplain.MaxCollectionItems)},
			wantProjectDir: true,
		},
		{
			name: "root_count_exceeds_max_collection_items_active_beyond_cap",
			st: func() hoststate.CoordinatorState {
				st := withRoots(baseOne, overflowRoots)
				st.ActiveRootID = overflowRoots[pongoplain.MaxCollectionItems+1].Ref.ID
				st.HasGit = false
				return st
			}(),
			wantSubstrs:    []string{"Workspace folders:", fmt.Sprintf("• $workspace_%d — workspace %d (session folder)", pongoplain.MaxCollectionItems+1, pongoplain.MaxCollectionItems+1), "3 additional folders are omitted from this prompt view", `cat "$workspace_0/file"`},
			forbidSubstrs:  []string{fmt.Sprintf("$workspace_%d", pongoplain.MaxCollectionItems-1)},
			wantProjectDir: true,
		},
		{
			name: "dual_active_second",
			st: pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
				return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
					c.TurnProfile.SurfaceID == "implement_investigate" && c.Loading == hoststate.LoadingAllLoaded &&
					c.RootTopology == hoststate.RootsDualActiveSecond
			}),
			wantSubstrs:    []string{"• $primary", "• $secondary (session folder)", `cat "$primary/file"`},
			forbidSubstrs:  []string{`cat "$secondary/file"`},
			wantProjectDir: true,
		},
		{
			name: "draft_layout",
			st: pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
				return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
					c.TurnProfile.SurfaceID == "implement_investigate" && c.Loading == hoststate.LoadingAllLoaded &&
					c.RootTopology == hoststate.RootsDraft
			}),
			wantSubstrs:    []string{"• $draft — Draft (session folder)"},
			forbidSubstrs:  []string{"requires approval", `cat "$`},
			wantProjectDir: true,
		},
		{
			name: "dual_sibling_exact_approval",
			st: pickCoordState(t, states, func(c hoststate.CoordinatorState) bool {
				return c.SessionMode == api.SessionModeAgent && c.Posture == api.SessionPostureBuild &&
					c.TurnProfile.SurfaceID == "implement_investigate" && c.Loading == hoststate.LoadingAllLoaded &&
					c.RootTopology == hoststate.RootsDualSiblingExactApproval
			}),
			wantSubstrs:    []string{"• $primary (session folder)", "• $vault (exact item access requires approval)", `cat "$vault/file"`},
			forbidSubstrs:  []string{restrictedPath},
			wantProjectDir: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Verify MergeWorkspaceRootsVars contract directly.
			if len(tc.st.Roots) > 0 {
				refs := make([]projectroot.RootRef, len(tc.st.Roots))
				activeID := tc.st.ActiveRootID
				for i, r := range tc.st.Roots {
					refs[i] = r.Ref
					if activeID == "" && r.Ref.IsPrimary {
						activeID = r.Ref.ID
					}
				}
				vars := map[string]any{}
				prompts.MergeWorkspaceRootsVars(vars, refs, activeID)
				_, hasProjectDir := vars["project_dir"]
				if hasProjectDir != tc.wantProjectDir {
					t.Errorf("MergeWorkspaceRootsVars project_dir present=%t, want %t", hasProjectDir, tc.wantProjectDir)
				}
			}

			auth := freezeCoord(t, tc.st)
			for _, verifyCmd := range []string{"", "./task test:digest"} {
				text := renderStandingForWitness(t, s, tc.st, verifyCmd)
				for _, want := range tc.wantSubstrs {
					if !strings.Contains(text, want) {
						t.Errorf("%s (verify=%q): standing prompt missing %q", tc.name, verifyCmd, want)
					}
				}
				for _, forbid := range tc.forbidSubstrs {
					if strings.Contains(text, forbid) {
						t.Errorf("%s (verify=%q): standing prompt unexpectedly contained %q", tc.name, verifyCmd, forbid)
					}
				}
				if viols := promptrender.EvaluateClaimsForTest(s, "workspace-roots/"+tc.name, text, auth, tc.st.SessionMode, tc.st.Posture, toolvocabtest.SubjectSelfNow(), false); len(viols) > 0 {
					t.Errorf("%s (verify=%q): claim violations: %v", tc.name, verifyCmd, viols[0])
				}
			}
		})
	}
}

// TestWorkerTaskAssignmentForwardedAttachmentsWitnesses verifies that
// WorkerTaskAssignment renders forwarded attachments across payload, document,
// image, and path kinds, enforces MaxForwardedAttachments elision, and remains
// claim-sound across worker vision and mutation authorities.
func TestWorkerTaskAssignmentForwardedAttachmentsWitnesses(t *testing.T) {
	t.Parallel()
	t.Cleanup(hoststate.HoldAuthorityMemos())
	s := mustStock(t)
	domains, err := hoststate.DefaultSeedDomains()
	if err != nil {
		t.Fatalf("DefaultSeedDomains: %v", err)
	}
	stockIdx := overlayIndexByID(t, domains, "stock")

	pickWorker := func(agent string, vision bool) hoststate.WorkerState {
		bv := hoststate.BranchMainGit
		if agent == "implementer" {
			bv = hoststate.BranchIsolatedWorker
		}
		ws, err := hoststate.ResolveWorkerSeed(t.Context(), domains, hoststate.WorkerSeed{
			OverlayIndex:      stockIdx,
			AgentID:           agent,
			Posture:           api.SessionPostureBuild,
			BranchView:        bv,
			RootCount:         1,
			Loading:           hoststate.WorkerLoadingAllLoaded,
			ParentSessionMode: api.SessionModeAgent,
			WebSearch:         true,
			Vision:            vision,
			ApprovalPosture:   gate.PostureBalanced,
			TempState:         hoststate.TempNone,
		})
		if err != nil || ws.Excluded {
			t.Fatalf("ResolveWorkerSeed(agent=%s, vision=%t): ws=%+v err=%v", agent, vision, ws, err)
		}
		return ws
	}

	mixedAttachments := []promptattach.ForwardedAttachment{
		{Filename: "design.pdf", MIME: "application/pdf", Path: "prompt-attachments/design.pdf", SizeBytes: 4096, Kind: promptattach.ForwardedPayload},
		{Filename: "diagram.png", MIME: "image/png", Path: "prompt-attachments/diagram.png", SizeBytes: 8192, Kind: promptattach.ForwardedPayload},
		{Filename: "notes.txt", MIME: "text/plain", Path: "prompt-attachments/notes.txt", SizeBytes: 256, Kind: promptattach.ForwardedPayload},
		{Filename: "main.go", MIME: "text/x-go", Path: "cmd/main.go", Kind: promptattach.ForwardedPathFile, StartLine: 10, EndLine: 25},
		{Filename: "pkg", MIME: "inode/directory", Path: "internal/pkg", Kind: promptattach.ForwardedPathFolder},
		{Filename: "report.md", MIME: "text/markdown", Path: "/outside/report.md", Kind: promptattach.ForwardedExternalFile},
		{Filename: "logs", MIME: "inode/directory", Path: "/outside/logs", Kind: promptattach.ForwardedExternalFolder},
	}

	overflowAttachments := make([]promptattach.ForwardedAttachment, inject.MaxForwardedAttachments+4)
	for i := range overflowAttachments {
		overflowAttachments[i] = promptattach.ForwardedAttachment{
			Filename:  fmt.Sprintf("doc-%02d.pdf", i+1),
			MIME:      "application/pdf",
			Path:      fmt.Sprintf("prompt-attachments/doc-%02d.pdf", i+1),
			SizeBytes: int64(1000 + i),
			Kind:      promptattach.ForwardedPayload,
		}
	}

	injRenderer := prompts.NewInjectRenderer(s.Engine())
	workerMatrix := []struct {
		name   string
		ws     hoststate.WorkerState
		mode   api.TaskScopeMode
		atts   []promptattach.ForwardedAttachment
		elided int
	}{
		{"implementer_vision_on_none", pickWorker("implementer", true), api.TaskScopeModeWrite, nil, 0},
		{"implementer_vision_off_mixed", pickWorker("implementer", false), api.TaskScopeModeWrite, mixedAttachments, 0},
		{"implementer_vision_on_mixed", pickWorker("implementer", true), api.TaskScopeModeWrite, mixedAttachments, 0},
		{"implementer_vision_on_overflow", pickWorker("implementer", true), api.TaskScopeModeWrite, overflowAttachments, 4},
		{"repo_researcher_vision_off_mixed", pickWorker("repo-researcher", false), api.TaskScopeModeRead, mixedAttachments, 0},
		{"repo_researcher_vision_on_overflow", pickWorker("repo-researcher", true), api.TaskScopeModeRead, overflowAttachments, 4},
	}

	for _, tc := range workerMatrix {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			auth, err := hoststate.FreezeWorkerAuthority(t.Context(), tc.ws)
			if err != nil {
				t.Fatalf("FreezeWorkerAuthority(%s): %v", tc.ws.ID, err)
			}
			in := inject.WorkerTaskAssignmentInput{
				Reader:      auth.Reader,
				SessionID:   "wsess-attach",
				WorkerName:  "w-attach",
				AgentType:   tc.ws.AgentID,
				HasGit:      tc.ws.HasGit,
				Charter:     api.WorkerTaskCharter{Goal: "Inspect attachments and code", DoneWhen: []string{"Verified"}},
				Scope:       api.TaskScope{Mode: tc.mode, Paths: []string{"internal/a/**"}},
				Attachments: tc.atts,
			}

			data := inject.BuildWorkerTaskAssignmentData(t.Context(), in)
			wantKept := len(tc.atts) - tc.elided
			if len(data.Attachments) != wantKept {
				t.Fatalf("kept attachments = %d, want %d", len(data.Attachments), wantKept)
			}

			block, err := inject.RenderWorkerTaskAssignment(t.Context(), injRenderer, in)
			if err != nil {
				t.Fatalf("RenderWorkerTaskAssignment: %v", err)
			}
			if len(tc.atts) == 0 {
				if strings.Contains(block, "Parent attachments") {
					t.Errorf("unexpected Parent attachments section when no attachments forwarded")
				}
			} else {
				if !strings.Contains(block, "Parent attachments") {
					t.Errorf("missing Parent attachments section")
				}
				if !strings.Contains(block, tc.atts[0].Filename) {
					t.Errorf("missing first attachment filename %q", tc.atts[0].Filename)
				}
			}
			if tc.elided > 0 {
				wantElision := fmt.Sprintf("forwarded attachments — showing %d of %d; %d not listed here", inject.MaxForwardedAttachments, len(tc.atts), tc.elided)
				if !strings.Contains(block, wantElision) {
					t.Errorf("missing elision note %q in:\n%s", wantElision, block)
				}
				if strings.Contains(block, tc.atts[len(tc.atts)-1].Filename) {
					t.Errorf("elided attachment %q unexpectedly rendered", tc.atts[len(tc.atts)-1].Filename)
				}
			}
			if viols := promptrender.EvaluateClaimsForTest(s, "worker-attach/"+tc.name, block, auth, tc.ws.ParentSessionMode, tc.ws.Posture, toolvocabtest.SubjectSelfNow(), true); len(viols) > 0 {
				t.Errorf("%s: claim violations: %v", tc.name, viols[0])
			}
		})
	}
}
