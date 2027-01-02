package prompts_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFolderVariablesPartialsRenderMatrix(t *testing.T) {
	t.Parallel()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	render := func(t *testing.T, name string, ctx map[string]any) string {
		t.Helper()
		out, err := engine.Render(t.Context(), name, ctx)
		testutil.FailErr(t, "render "+name, err)
		return out
	}

	restricted, err := configdir.Root()
	testutil.FailErr(t, "configdir.Root", err)

	multiRoots := []projectroot.RootRef{
		{ID: "r1", Label: "Grafana Dash", Variable: "grafana_dash", Path: "/work/Grafana Dash", IsPrimary: true},
		{ID: "r2", Label: "payments-api", Variable: "payments_api", Path: "/work/payments-api"},
		{ID: "r3", Label: "vault", Variable: "vault", Path: restricted},
	}

	overCap := make([]projectroot.RootRef, pongoplain.MaxCollectionItems+5)
	for i := range overCap {
		overCap[i] = projectroot.RootRef{
			ID:        fmt.Sprintf("r%03d", i+1),
			Label:     fmt.Sprintf("repo-%03d", i+1),
			Variable:  fmt.Sprintf("repo_%03d", i+1),
			Path:      fmt.Sprintf("/work/repo-%03d", i+1),
			IsPrimary: i == 0,
		}
	}

	cases := []struct {
		name       string
		roots      []projectroot.RootRef
		activeID   string
		scratchDir string
	}{
		{name: "zero_roots_no_scratch", roots: nil, activeID: "", scratchDir: ""},
		{name: "one_root_with_scratch", roots: multiRoots[:1], activeID: "r1", scratchDir: "/state/scratch/s1"},
		{name: "multi_roots_with_restricted_and_scratch", roots: multiRoots, activeID: "r1", scratchDir: "/state/scratch/s1"},
		{name: "multi_roots_without_scratch", roots: multiRoots, activeID: "r1", scratchDir: ""},
		{name: "over_cap_roots_with_scratch", roots: overCap, activeID: "r001", scratchDir: "/state/scratch/s1"},
		{name: "active_root_listed_second", roots: multiRoots, activeID: "r2", scratchDir: ""},
		{name: "only_exact_approval_sibling", roots: []projectroot.RootRef{multiRoots[0], multiRoots[2]}, activeID: "r1", scratchDir: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := map[string]any{
				"root_count":                    len(tc.roots),
				"has_workspace_roots":           len(tc.roots) > 0,
				"session_scratch_dir":           tc.scratchDir,
				"profile_has_command":           true,
				"command_runs_programs":         true,
				"profile_command_mutation":      true,
				"profile_command_external_exec": true,
				"reviews_confined_writes":       true,
			}
			rows, omitted := prompts.WorkspaceRootRows(tc.roots, tc.activeID)
			prompts.SetWorkspaceRootRows(ctx, rows, omitted)
			ws := render(t, "partials/workspace-roots.md", ctx)
			cs := render(t, "partials/command-surface.md", ctx)
			t.Logf("%s: workspace-roots=%dB command-surface=%dB total=%dB", tc.name, len(ws), len(cs), len(ws)+len(cs))
			combined := ws + "\n" + cs

			// The cross-root example reads exactly the host-chosen sibling,
			// and no other listed folder.
			sibling, _ := ctx["sibling_root_variable"].(string)
			for _, r := range rows {
				v := r["variable"].(string)
				if got := strings.Contains(ws, `cat "$`+v+`/`); got != (v == sibling) {
					t.Fatalf("example for $%s = %t with sibling %q in %s", v, got, sibling, ws)
				}
			}
			if strings.Contains(combined, "@") {
				t.Fatalf("unexpected '@' in rendered partials:\n%s", combined)
			}
			for _, r := range tc.roots {
				if r.Path != "" && strings.Contains(combined, r.Path) {
					t.Fatalf("host path %q leaked into rendered partials:\n%s", r.Path, combined)
				}
			}
			if tc.scratchDir == "" {
				if strings.Contains(combined, "$scratch") || strings.Contains(combined, "scratch") {
					t.Fatalf("scratch mentioned when session_scratch_dir is empty:\n%s", combined)
				}
			} else if len(tc.roots) > 0 {
				if !strings.Contains(ws, "$scratch") {
					t.Fatalf("expected $scratch in workspace-roots.md when scratch is present:\n%s", ws)
				}
			}
			if omitted > 0 {
				prompts.SetWorkspaceRootRows(ctx, rows, 0)
				if render(t, "partials/workspace-roots.md", ctx) == ws {
					t.Fatalf("omitted folders are not mentioned in workspace-roots.md:\n%s", ws)
				}
			}
		})
	}
}
