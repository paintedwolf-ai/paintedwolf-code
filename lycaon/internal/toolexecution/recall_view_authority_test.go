package toolexecution_test

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func fullRecallTestSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query":   map[string]any{"type": "string"},
			"history": map[string]any{"type": "object"},
			"record":  map[string]any{"type": "object"},
			"window":  map[string]any{"type": "object"},
			"widen":   map[string]any{"type": "string"},
			"limit":   map[string]any{"type": "integer"},
		},
	}
}

func newRecallAuthorityMetadata(t *testing.T, profiles []sandbox.ToolProfile) (*toolexecution.Metadata, *sandbox.Boundary) {
	t.Helper()
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", reg.Register(recall.ToolName, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "{}", nil
	}))
	reg.SetMeta(tools.ToolMeta{
		Name:       recall.ToolName,
		ArgsSchema: fullRecallTestSchema(),
	})
	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
	policy := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), nil)
	return toolexecution.NewMetadata(reg, policy, nil), boundary
}

func TestSingleEffectiveTurnAuthorityProjectDenyRestrictedWorkflowAndLegacyScanOnly(t *testing.T) {
	// 1. Project override denial against stock allow (coordinator + worker paths).
	stockCoordinator := sandbox.ToolProfile{
		ID:          "coordinator",
		Tools:       map[string]bool{"recall": true},
		StickyTools: map[string]bool{"recall": true},
		RecallViews: []string{"scan.list", "scan.summary", "scan.findings", "scan.compare"},
	}
	stockWorker := sandbox.ToolProfile{
		ID:          "explore_readonly",
		Tools:       map[string]bool{"recall": true},
		StickyTools: map[string]bool{"recall": true},
		RecallViews: []string{"scan.list", "scan.summary", "scan.findings", "scan.compare"},
	}
	meta, _ := newRecallAuthorityMetadata(t, []sandbox.ToolProfile{stockCoordinator, stockWorker})

	for _, profileID := range []string{"coordinator", "explore_readonly"} {
		t.Run("project_deny/"+profileID, func(t *testing.T) {
			overridden := stockCoordinator
			overridden.ID = profileID
			overridden.DenyTools = []string{"scan_query"}
			ctx := sandbox.WithSessionProfiles(context.Background(), []sandbox.ToolProfile{overridden})

			listed, err := meta.List(ctx, platform.ToolFilter{ProfileID: profileID})
			testutil.FailErr(t, "List with project deny", err)
			if len(listed) != 1 || listed[0].Name != recall.ToolName {
				t.Fatalf("listed = %+v, want [recall]", listed)
			}
			if slices.Contains(listed[0].RecallViews, "scan.findings") {
				t.Fatalf("project deny of scan_query must exclude scan.findings from RecallViews: %v", listed[0].RecallViews)
			}
			for _, want := range []string{"scan.list", "scan.summary", "scan.compare"} {
				if !slices.Contains(listed[0].RecallViews, want) {
					t.Fatalf("expected %q in RecallViews, got %v", want, listed[0].RecallViews)
				}
			}

			// Single turn authority enforces the exact same view set at dispatch and help.
			reg := recall.NewStockRecordRegistry()
			auth := native.TurnReachRecordAuthorizer(reg)
			tctx := tools.ToolContext{
				Turn: tools.InvocationTurn{
					TurnOfferedToolNames: []string{"recall"},
					TurnRecallViews:      listed[0].RecallViews,
					TurnToolPlan:         toolsurface.Compile([]string{"recall"}, []string{"recall"}),
				},
			}
			callCtx := native.WithRecallToolContext(ctx, tctx)
			if auth(callCtx, recall.Caller{SessionID: "s1"}, "scan.findings") {
				t.Fatal("TurnReachRecordAuthorizer must deny project-denied scan.findings")
			}
			if !auth(callCtx, recall.Caller{SessionID: "s1"}, "scan.summary") {
				t.Fatal("TurnReachRecordAuthorizer must allow non-denied scan.summary")
			}
		})
	}

	// 2. Restricted workflow excludes recall from the turn: no profile fallback may widen access.
	t.Run("restricted_workflow_no_fallback", func(t *testing.T) {
		reg := recall.NewStockRecordRegistry()
		auth := native.TurnReachRecordAuthorizer(reg)
		tctx := tools.ToolContext{
			Turn: tools.InvocationTurn{
				TurnOfferedToolNames: []string{"pack_board"},
				TurnRecallViews:      nil,
				TurnToolPlan:         toolsurface.Compile([]string{"pack_board"}, []string{"pack_board"}),
			},
		}
		callCtx := native.WithRecallToolContext(context.Background(), tctx)
		for _, view := range []string{"scan.list", "scan.summary", "scan.findings", "scan.compare"} {
			if auth(callCtx, recall.Caller{SessionID: "s1"}, view) {
				t.Fatalf("restricted workflow without recall must deny %q", view)
			}
		}
	})

	// 3. Legacy scan-only profile without generic recall parses cleanly and projects record-only recall.
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{
			name: "legacy_operation_grant_without_recall",
			yaml: "id: scan_only_legacy\ndescription: legacy scan summary only\ntools:\n  scan_summary: sticky\n",
		},
		{
			name: "view_only_profile_without_recall",
			yaml: "id: scan_only_views\ndescription: view-only scan summary\ntools: {}\nrecall_views: [scan.summary]\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof, err := sandbox.ParseToolProfile([]byte(tc.yaml), sandbox.PathScopeRegistry{})
			testutil.FailErr(t, "ParseToolProfile", err)

			legacyMeta, _ := newRecallAuthorityMetadata(t, []sandbox.ToolProfile{prof})
			listed, err := legacyMeta.List(context.Background(), platform.ToolFilter{ProfileID: prof.ID})
			testutil.FailErr(t, "List scan-only profile", err)
			if len(listed) != 1 || listed[0].Name != recall.ToolName {
				t.Fatalf("expected record-only recall offered, got %+v", listed)
			}
			if !slices.Equal(listed[0].RecallViews, []string{"scan.summary"}) {
				t.Fatalf("RecallViews = %v, want [scan.summary]", listed[0].RecallViews)
			}
			props, _ := listed[0].ArgsSchema["properties"].(map[string]any)
			if _, hasRecord := props["record"]; !hasRecord {
				t.Fatalf("record-only schema missing record property: %+v", listed[0].ArgsSchema)
			}
			for _, forbidden := range []string{"query", "history", "window", "widen", "limit"} {
				if _, exists := props[forbidden]; exists {
					t.Fatalf("record-only schema must omit %q, got %+v", forbidden, props)
				}
			}
		})
	}
}
