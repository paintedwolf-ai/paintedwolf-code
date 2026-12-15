package assembly

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

type workspaceRootLayoutCase struct {
	name               string
	roots              []projectroot.RootRef
	activeID           string
	wantRows           int
	wantOmitted        int
	wantActiveVariable string
	wantActiveExact    bool
	wantSibling        string
	wantProjectDir     bool
	wantProjectDirPath string
}

func TestLiveAssemblyWorkspaceRootLayouts(t *testing.T) {
	stateRoot := t.TempDir()
	t.Setenv(configdir.EnvConfigDir, stateRoot)

	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})

	restrictedPath := ""
	for _, p := range append(confine.CurrentControlPlane().Tops, confine.KeyMaterialWritePaths()...) {
		if p != "" && confine.PathObservationRestricted(p) {
			restrictedPath = p
			break
		}
	}
	if restrictedPath == "" {
		t.Fatal("expected at least one observation-restricted path")
	}
	draftPath := enginepaths.DraftWorkspaceUnder(stateRoot, "live-assembly-draft")
	assertRecognizedDraftPath(t, stateRoot, draftPath)

	layouts := liveAssemblyWorkspaceRootLayoutCases(restrictedPath, draftPath)
	for _, tc := range layouts {
		for _, withCommand := range []bool{true, false} {
			cmdLabel := "cmd_off"
			if withCommand {
				cmdLabel = "cmd_on"
			}
			t.Run(tc.name+"/"+cmdLabel, func(t *testing.T) {
				assertLiveAssemblyWorkspaceRootLayout(t, engine, profiles, restrictedPath, tc, withCommand)
			})
		}
	}
}

func assertRecognizedDraftPath(t *testing.T, stateRoot, draftPath string) {
	t.Helper()
	if !confine.PathObservationRestricted(stateRoot) {
		t.Fatalf("expected control-plane state root %q to be observation-restricted", stateRoot)
	}
	cp := confine.CurrentControlPlane()
	canonState := fspath.CanonicalPath(stateRoot)
	canonDraft := fspath.CanonicalPath(draftPath)
	canonDraftsRoot := fspath.CanonicalPath(enginepaths.DraftsRootUnder(stateRoot))
	if !confine.PathAtOrUnder(canonDraft, canonState) {
		t.Fatalf("draft path %q does not lie under control-plane state root %q", canonDraft, canonState)
	}
	if !slices.Contains(cp.Workspaces, canonDraftsRoot) || !confine.PathAtOrUnder(canonDraft, canonDraftsRoot) {
		t.Fatalf("draft path %q is not carved out in CurrentControlPlane().Workspaces (%v)", canonDraft, cp.Workspaces)
	}
	if cp.Contains(canonDraft) || confine.PathObservationRestricted(draftPath) {
		t.Fatalf("draft path %q should be allowed back as a draft workspace, not restricted", draftPath)
	}
}

func liveAssemblyWorkspaceRootLayoutCases(restrictedPath, draftPath string) []workspaceRootLayoutCase {
	cappedRoots := make([]projectroot.RootRef, pongoplain.MaxCollectionItems+2)
	for i := range cappedRoots {
		cappedRoots[i] = projectroot.RootRef{
			ID:        fmt.Sprintf("r%02d", i),
			Label:     fmt.Sprintf("folder-%02d", i),
			Variable:  fmt.Sprintf("folder_%02d", i),
			Path:      fmt.Sprintf("/abs/folder-%02d", i),
			IsPrimary: i == 0,
		}
	}
	return []workspaceRootLayoutCase{
		{
			name: "no_root",
		},
		{
			name: "single_root",
			roots: []projectroot.RootRef{
				{ID: "r1", Label: "repo", Variable: "repo", Path: "/abs/repo", IsPrimary: true},
			},
			activeID:           "r1",
			wantRows:           1,
			wantActiveVariable: "repo",
			wantProjectDir:     true,
			wantProjectDirPath: "/abs/repo",
		},
		{
			name: "multi_root_primary_active",
			roots: []projectroot.RootRef{
				{ID: "r1", Label: "api", Variable: "api", Path: "/abs/api", IsPrimary: true},
				{ID: "r2", Label: "web", Variable: "web", Path: "/abs/web"},
			},
			activeID:           "r1",
			wantRows:           2,
			wantActiveVariable: "api",
			wantSibling:        "web",
			wantProjectDir:     true,
		},
		{
			name: "multi_root_reassigned_second_active",
			roots: []projectroot.RootRef{
				{ID: "r1", Label: "api", Variable: "api", Path: "/abs/api", IsPrimary: true},
				{ID: "r2", Label: "web", Variable: "web", Path: "/abs/web"},
			},
			activeID:           "r2",
			wantRows:           2,
			wantActiveVariable: "web",
			wantSibling:        "api",
			wantProjectDir:     true,
		},
		{
			name: "restricted_active",
			roots: []projectroot.RootRef{
				{ID: "r1", Label: "vault", Variable: "vault", Path: restrictedPath, IsPrimary: true},
			},
			activeID:           "r1",
			wantRows:           1,
			wantActiveVariable: "vault",
			wantActiveExact:    true,
			wantProjectDir:     false,
		},
		{
			name:               "capped_active_beyond_limit",
			roots:              cappedRoots,
			activeID:           cappedRoots[len(cappedRoots)-1].ID,
			wantRows:           pongoplain.MaxCollectionItems,
			wantOmitted:        2,
			wantActiveVariable: cappedRoots[len(cappedRoots)-1].Variable,
			wantSibling:        "folder_00",
			wantProjectDir:     true,
		},
		{
			name: "draft_layout",
			roots: []projectroot.RootRef{
				{ID: "r1", Label: "Draft", Variable: "draft", Path: draftPath, IsPrimary: true},
			},
			activeID:           "r1",
			wantRows:           1,
			wantActiveVariable: "draft",
			wantProjectDir:     true,
			wantProjectDirPath: draftPath,
		},
	}
}

func assertLiveAssemblyWorkspaceRootLayout(
	t *testing.T,
	engine *prompts.FileTemplateEngine,
	profiles []sandbox.ToolProfile,
	restrictedPath string,
	tc workspaceRootLayoutCase,
	withCommand bool,
) {
	t.Helper()
	rows, omitted := prompts.WorkspaceRootRows(tc.roots, tc.activeID)
	activePath := ""
	if r, err := projectroot.ActiveRoot(tc.roots, tc.activeID); err == nil && !confine.PathObservationRestricted(r.Path) {
		activePath = r.Path
	}
	vars := map[string]any{}
	mergeWorkspaceRootTurnVars(vars, rows, activePath, omitted)

	gotRows, _ := vars["workspace_roots"].([]map[string]any)
	if len(gotRows) != tc.wantRows {
		t.Fatalf("workspace_roots len = %d, want %d", len(gotRows), tc.wantRows)
	}
	if gotOmitted, _ := vars["workspace_roots_omitted_count"].(int); gotOmitted != tc.wantOmitted {
		t.Fatalf("workspace_roots_omitted_count = %d, want %d", gotOmitted, tc.wantOmitted)
	}
	gotSibling, _ := vars["sibling_root_variable"].(string)
	if gotSibling != tc.wantSibling {
		t.Fatalf("sibling_root_variable = %q, want %q", gotSibling, tc.wantSibling)
	}
	gotProjectDir, hasProjectDir := vars["project_dir"]
	if hasProjectDir != tc.wantProjectDir {
		t.Fatalf("project_dir present = %t, want %t", hasProjectDir, tc.wantProjectDir)
	}
	if tc.wantProjectDirPath != "" && gotProjectDir != tc.wantProjectDirPath {
		t.Fatalf("project_dir = %v, want %q", gotProjectDir, tc.wantProjectDirPath)
	}
	activeCount := 0
	for _, row := range gotRows {
		if row["is_active"] == true {
			activeCount++
			if row["variable"] != tc.wantActiveVariable {
				t.Errorf("active row variable = %v, want %q", row["variable"], tc.wantActiveVariable)
			}
			gotExact, _ := row["requires_exact_approval"].(bool)
			if gotExact != tc.wantActiveExact {
				t.Errorf("active row requires_exact_approval = %t, want %t", gotExact, tc.wantActiveExact)
			}
		}
	}
	wantActiveCount := 0
	if tc.wantActiveVariable != "" {
		wantActiveCount = 1
	}
	if activeCount != wantActiveCount {
		t.Fatalf("active row count = %d, want %d", activeCount, wantActiveCount)
	}

	surfaceID := "implement_investigate"
	if len(tc.roots) == 0 {
		surfaceID = "implement_park"
	}
	plan, err := prompts.CompileSurfacePlan(surfaceID, len(tc.roots))
	testutil.FailErr(t, "compile plan", err)
	offered := plan.ImmediateNames()
	if !withCommand {
		filtered := make([]string, 0, len(offered))
		for _, name := range offered {
			if name == "command" {
				continue
			}
			filtered = append(filtered, name)
		}
		plan = toolsurface.Compile(filtered, nil)
		offered = filtered
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: len(tc.roots),
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: surfaceID,
		Plan:      plan,
		Offered:   offered,
	})
	testutil.FailErr(t, "new reader", err)

	rendered, err := renderStandingPrompt(t.Context(), engine, standingPromptInputs{
		PromptRevision: "rev-1",
		Profile: standingProfileInputs{
			SurfaceID:       surfaceID,
			SurfaceTemplate: surface.CoordinatorCoreTemplate,
		},
		Vars:             vars,
		RootCount:        len(tc.roots),
		WebSearchEnabled: true,
	}.withReader(reader))
	testutil.FailErr(t, "renderStandingPrompt", err)
	if strings.Contains(rendered, restrictedPath) {
		t.Errorf("standing prompt leaked restricted host path %q", restrictedPath)
	}
}
