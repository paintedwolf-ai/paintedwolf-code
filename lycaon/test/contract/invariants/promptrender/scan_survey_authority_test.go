package promptrender

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

type scanSurveyAuthorityCase struct {
	name                 string
	profileID            string
	yaml                 string
	offered              []string
	deferred             []string
	roots                int
	wantViews            map[string]bool
	wantLoaderExecutable bool
}

func scanSurveyAuthorityCases() []scanSurveyAuthorityCase {
	return []scanSurveyAuthorityCase{
		{
			name:      "coordinator_all_authorized",
			profileID: "coordinator",
			yaml:      "id: coordinator\ntools:\n  recall: sticky\n  command: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\n",
			offered:   []string{"recall", "command"},
			roots:     1,
			wantViews: map[string]bool{"scan.list": true, "scan.summary": true, "scan.findings": true, "scan.compare": true},
		},
		{
			name:      "worker_all_authorized",
			profileID: "explore_readonly",
			yaml:      "id: explore_readonly\ntools:\n  recall: sticky\n  command: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\n",
			offered:   []string{"recall", "command"},
			roots:     1,
			wantViews: map[string]bool{"scan.list": true, "scan.summary": true, "scan.findings": true, "scan.compare": true},
		},
		{
			name:      "worker_scan_list_only",
			profileID: "explore_readonly",
			yaml:      "id: explore_readonly\ntools:\n  recall: sticky\nrecall_views: [scan.list]\n",
			offered:   []string{"recall"},
			roots:     1,
			wantViews: map[string]bool{"scan.list": true},
		},
		{
			name:      "worker_scan_findings_only",
			profileID: "explore_readonly",
			yaml:      "id: explore_readonly\ntools:\n  recall: sticky\nrecall_views: [scan.findings]\n",
			offered:   []string{"recall"},
			roots:     1,
			wantViews: map[string]bool{"scan.findings": true},
		},
		{
			name:      "coordinator_explicit_deny_scan_compare",
			profileID: "coordinator",
			yaml:      "id: coordinator\ntools:\n  recall: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\ndeny_recall_views: [scan.compare]\n",
			offered:   []string{"recall"},
			roots:     1,
			wantViews: map[string]bool{"scan.list": true, "scan.summary": true, "scan.findings": true},
		},
		{
			name:      "worker_request_tools_with_recall_denied",
			profileID: "explore_readonly",
			yaml:      "id: explore_readonly\ntools:\n  request_tools: sticky\n  command: true\ndeny_tools: [recall]\n",
			offered:   []string{"request_tools"},
			deferred:  []string{"command"},
			roots:     1,
			wantViews: map[string]bool{},
		},
		{
			name:      "worker_request_tools_generic_recall_only",
			profileID: "explore_readonly",
			yaml:      "id: explore_readonly\ntools:\n  request_tools: sticky\n  recall: true\n",
			offered:   []string{"request_tools"},
			deferred:  []string{"recall"},
			roots:     1,
			wantViews: map[string]bool{},
		},
		{
			name:      "worker_request_tools_rootless_deferred_recall",
			profileID: "explore_readonly",
			yaml:      "id: explore_readonly\ntools:\n  request_tools: sticky\n  recall: true\nrecall_views: [scan.findings]\n",
			offered:   []string{"request_tools"},
			deferred:  []string{"recall"},
			roots:     0,
			wantViews: map[string]bool{},
		},
		{
			name:                 "worker_request_tools_legitimately_deferred_scan_findings",
			profileID:            "explore_readonly",
			yaml:                 "id: explore_readonly\ntools:\n  request_tools: sticky\n  recall: true\nrecall_views: [scan.findings]\n",
			offered:              []string{"request_tools"},
			deferred:             []string{"recall"},
			roots:                1,
			wantViews:            map[string]bool{},
			wantLoaderExecutable: true,
		},
	}
}

// TestSecurityScanSurveyArchetypeReachAndRuntimeAuthority verifies that the
// rendered security_scan_survey archetype and coordinator security plan agree
// with runtime TurnReachRecordAuthorizer across coordinator and worker roles,
// partial view grants, explicit denies, zero roots, and request_tools states.
func TestSecurityScanSurveyArchetypeReachAndRuntimeAuthority(t *testing.T) {
	ctx := context.Background()
	reg := recall.NewStockRecordRegistry()
	authorizer := native.TurnReachRecordAuthorizer(reg)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	scanViews := []string{"scan.list", "scan.summary", "scan.findings", "scan.compare"}

	for _, tc := range scanSurveyAuthorityCases() {
		t.Run(tc.name, func(t *testing.T) {
			prof, err := sandbox.ParseToolProfile([]byte(tc.yaml), sandbox.PathScopeRegistry{})
			testutil.FailErr(t, "ParseToolProfile", err)

			plan := toolsurface.Compile(tc.offered, tc.deferred)
			reader, err := prompts.NewReader(prompts.HostFacts{
				Profiles:  []sandbox.ToolProfile{prof},
				RootCount: tc.roots,
				HasGit:    tc.roots > 0,
			}, prompts.TurnProjection{
				ProfileID: tc.profileID,
				Plan:      plan,
				Offered:   tc.offered,
			})
			testutil.FailErr(t, "NewReader", err)
			facts := reader.Facts()

			tctx := tools.ToolContext{
				Turn: tools.InvocationTurn{
					TurnOfferedToolNames:   tc.offered,
					TurnToolPlan:           plan,
					RecallViewGrants:       prof.RecallViewGrants,
					RecallViewDenies:       prof.RecallViewDenies,
					RecallRecordOnly:       prof.RecallRecordOnlyProjection(),
					RecallExplicitlyDenied: prof.ToolDenied("recall"),
					TurnRootCount:          tc.roots,
					TurnRootCountKnown:     true,
				},
			}
			authCtx := native.WithRecallToolContext(ctx, tctx)

			// Prompt facts and runtime TurnReachRecordAuthorizer must agree on every scan.* view.
			for _, view := range scanViews {
				want := tc.wantViews[view]
				gotRuntime := authorizer(authCtx, recall.Caller{}, view)
				if gotRuntime != want {
					t.Fatalf("runtime authorizer(%s) = %v, want %v", view, gotRuntime, want)
				}
				factKey := "profile_has_recall_" + strings.ReplaceAll(view, ".", "_")
				if facts[factKey] != want {
					t.Fatalf("reader fact %s = %v, want %v", factKey, facts[factKey], want)
				}
			}

			// Verify loader fallback matches post-load runtime reachability of scan.findings.
			if facts["profile_can_request_recall_scan_findings"] != tc.wantLoaderExecutable {
				t.Fatalf("profile_can_request_recall_scan_findings = %v, want %v",
					facts["profile_can_request_recall_scan_findings"], tc.wantLoaderExecutable)
			}
			if tc.wantLoaderExecutable {
				postLoadTurn := tctx.Turn
				postLoadTurn.TurnOfferedToolNames = append(append([]string(nil), tc.offered...), "recall")
				postLoadTurn.TurnToolPlan = toolsurface.Compile(postLoadTurn.TurnOfferedToolNames, nil)
				postLoadCtx := native.WithRecallToolContext(ctx, tools.ToolContext{Turn: postLoadTurn})
				if !authorizer(postLoadCtx, recall.Caller{}, "scan.findings") {
					t.Fatal("loader fallback promised scan.findings, but runtime authorizer denied it after load")
				}
			}

			// Render actual security_scan_survey archetype (worker) or coordinator-security-plan (coordinator).
			tmpl := "archetypes/security_scan_survey.md"
			if tc.profileID == "coordinator" {
				tmpl = "guidance/coordinator-security-plan.md"
			}
			rendered, err := engine.Render(ctx, tmpl, facts)
			testutil.FailErr(t, "render "+tmpl, err)
			for _, view := range scanViews {
				if !tc.wantViews[view] && !(tc.wantLoaderExecutable && view == "scan.findings") && strings.Contains(rendered, view) {
					t.Fatalf("%s prescribed unauthorized %s:\n%s", tmpl, view, rendered)
				}
			}
			if !tc.wantLoaderExecutable && strings.Contains(rendered, "load `recall` with `request_tools`") {
				t.Fatalf("%s promised request_tools load for unreachable scan.findings:\n%s", tmpl, rendered)
			}
		})
	}
}
