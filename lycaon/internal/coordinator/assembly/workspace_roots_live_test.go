package assembly

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestLiveAssemblyWorkspaceRootLayouts(t *testing.T) {
	t.Parallel()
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
	draftPath := "/tmp/live-assembly-draft"
	if base, err := configdir.UserConfigDir(); err == nil && strings.TrimSpace(base) != "" {
		draftPath = enginepaths.DraftWorkspaceUnder(base, "live-assembly-draft")
	}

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

	layouts := []struct {
		name               string
		roots              []projectroot.RootRef
		activeID           string
		wantSubstrs        []string
		wantWithCommand    []string
		forbidSubstrs      []string
		forbidWithCommand  []string
		forbidWithoutCmd   []string
	}{
		{
			name:        "no_root",
			wantSubstrs: []string{"No folder is attached."},
			forbidSubstrs: []string{
				"Workspace folders:",
				`cat "$`,
			},
		},
		{
			name: "single_root",
			roots: []projectroot.RootRef{
				{ID: "r1", Label: "repo", Variable: "repo", Path: "/abs/repo", IsPrimary: true},
			},
			activeID:          "r1",
			wantSubstrs:       []string{"• $repo (session folder)"},
			forbidSubstrs:     []string{"For a sibling folder", `cat "$`},
			wantWithCommand:   []string{"Braces delimit names."},
			forbidWithoutCmd:  []string{"Braces delimit names."},
		},
		{
			name: "multi_root_primary_active",
			roots: []projectroot.RootRef{
				{ID: "r1", Label: "api", Variable: "api", Path: "/abs/api", IsPrimary: true},
				{ID: "r2", Label: "web", Variable: "web", Path: "/abs/web"},
			},
			activeID:         "r1",
			wantSubstrs:      []string{"• $api (session folder)", "• $web"},
			wantWithCommand:  []string{`For a sibling folder, use ` + "`cat \"$web/file\"`."},
			forbidWithoutCmd: []string{`For a sibling folder`, `cat "$`},
		},
		{
			name: "multi_root_reassigned_second_active",
			roots: []projectroot.RootRef{
				{ID: "r1", Label: "api", Variable: "api", Path: "/abs/api", IsPrimary: true},
				{ID: "r2", Label: "web", Variable: "web", Path: "/abs/web"},
			},
			activeID:          "r2",
			wantSubstrs:       []string{"• $api", "• $web (session folder)"},
			wantWithCommand:   []string{`For a sibling folder, use ` + "`cat \"$api/file\"`."},
			forbidWithCommand: []string{`cat "$web/file"`},
			forbidWithoutCmd:  []string{`For a sibling folder`, `cat "$`},
		},
		{
			name: "restricted_active",
			roots: []projectroot.RootRef{
				{ID: "r1", Label: "vault", Variable: "vault", Path: restrictedPath, IsPrimary: true},
			},
			activeID:      "r1",
			wantSubstrs:   []string{"• $vault (session folder) (exact item access requires approval)"},
			forbidSubstrs: []string{restrictedPath, "For a sibling folder", `cat "$`},
		},
		{
			name:             "capped_active_beyond_limit",
			roots:            cappedRoots,
			activeID:         cappedRoots[len(cappedRoots)-1].ID,
			wantSubstrs:      []string{"• $folder_00", fmt.Sprintf("• $folder_%02d — folder-%02d (session folder)", len(cappedRoots)-1, len(cappedRoots)-1), "2 additional folders are omitted"},
			wantWithCommand:  []string{`For a sibling folder, use ` + "`cat \"$folder_00/file\"`."},
			forbidWithoutCmd: []string{`For a sibling folder`, `cat "$`},
		},
		{
			name: "draft_layout",
			roots: []projectroot.RootRef{
				{ID: "r1", Label: "Draft", Variable: "draft", Path: draftPath, IsPrimary: true},
			},
			activeID:      "r1",
			wantSubstrs:   []string{"• $draft — Draft (session folder)"},
			forbidSubstrs: []string{"requires approval", "For a sibling folder", `cat "$`},
		},
	}

	for _, tc := range layouts {
		for _, withCommand := range []bool{true, false} {
			cmdLabel := "cmd_off"
			if withCommand {
				cmdLabel = "cmd_on"
			}
			t.Run(tc.name+"/"+cmdLabel, func(t *testing.T) {
				t.Parallel()
				rows, omitted := prompts.WorkspaceRootRows(tc.roots, tc.activeID)
				activePath := ""
				if r, err := projectroot.ActiveRoot(tc.roots, tc.activeID); err == nil && !confine.PathObservationRestricted(r.Path) {
					activePath = r.Path
				}
				vars := map[string]any{}
				mergeWorkspaceRootTurnVars(vars, rows, activePath, omitted)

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

				for _, want := range tc.wantSubstrs {
					if !strings.Contains(rendered, want) {
						t.Errorf("missing %q in:\n%s", want, rendered)
					}
				}
				for _, forbid := range tc.forbidSubstrs {
					if strings.Contains(rendered, forbid) {
						t.Errorf("unexpected %q in:\n%s", forbid, rendered)
					}
				}
				if withCommand {
					for _, want := range tc.wantWithCommand {
						if !strings.Contains(rendered, want) {
							t.Errorf("missing %q with command offered in:\n%s", want, rendered)
						}
					}
					for _, forbid := range tc.forbidWithCommand {
						if strings.Contains(rendered, forbid) {
							t.Errorf("unexpected %q with command offered in:\n%s", forbid, rendered)
						}
					}
				} else {
					for _, forbid := range tc.forbidWithoutCmd {
						if strings.Contains(rendered, forbid) {
							t.Errorf("unexpected %q without command offered in:\n%s", forbid, rendered)
						}
					}
				}
			})
		}
	}
}
