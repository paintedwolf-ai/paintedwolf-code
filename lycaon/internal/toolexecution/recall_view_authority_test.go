package toolexecution_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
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

func newRecallAuthorityHarness(t *testing.T, profiles []sandbox.ToolProfile, runtimeDeny func(string) bool) (*toolexecution.Metadata, *tools.DefaultRegistry) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "recall-authority.db")
	recallSvc := recall.NewService(sqlDB, t.TempDir())
	testutil.FailErr(t, "bind scan views", native.BindRecallDomainViews(recallSvc, native.DomainViewBindings{
		ScanList: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return `{"count":0,"scans":[]}`, nil
		},
		ScanSummary: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return `{"id":"scan-1","status":"complete"}`, nil
		},
		ScanFindings: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return `{"scan_id":"scan-1","findings":[]}`, nil
		},
		ScanCompare: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return `{"new_count":0,"resolved_count":0}`, nil
		},
	}))
	recallSvc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(recallSvc.RecordRegistry()))
	recallSvc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error {
		return nil
	})

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(reg, recallSvc))
	reg.SetMeta(tools.ToolMeta{
		Name:       recall.ToolName,
		ArgsSchema: fullRecallTestSchema(),
	})

	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
	profilePolicy := toolprofiles.NewProfilePolicyEngine(boundary)
	if runtimeDeny != nil {
		profilePolicy.SetRuntimeToolDeny(runtimeDeny)
	}
	policy := toolexecution.NewApprovalPolicyEngine(profilePolicy, nil)
	return toolexecution.NewMetadata(reg, policy, nil), reg
}

func buildTurnContextFromListing(sessionID string, listed []tools.ToolMeta) tools.ToolContext {
	offered := make([]string, 0, len(listed))
	schemas := make(map[string]map[string]any, len(listed))
	var recallViews []string
	for _, m := range listed {
		offered = append(offered, m.Name)
		schemas[m.Name] = m.ArgsSchema
		if m.Name == recall.ToolName {
			recallViews = slices.Clone(m.RecallViews)
		}
	}
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames:   offered,
			TurnOfferedToolSchemas: schemas,
			TurnRecallViews:        recallViews,
			TurnToolPlan:           toolsurface.Compile(offered, offered),
		},
	}
}

func TestRecallViewAuthorityListingTurnConstructionAndInvocation(t *testing.T) {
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

	// (1) Workflow/runtime excludes recall and all scan operations despite profile grants.
	for _, profileID := range []string{"coordinator", "explore_readonly"} {
		t.Run("workflow_excludes_recall_and_scans/"+profileID, func(t *testing.T) {
			meta, reg := newRecallAuthorityHarness(t, []sandbox.ToolProfile{stockCoordinator, stockWorker}, func(tool string) bool {
				return tool == "recall" || tool == "scan_list" || tool == "scan_summary" || tool == "scan_query" || tool == "scan_compare"
			})
			listed, err := meta.List(context.Background(), platform.ToolFilter{ProfileID: profileID})
			testutil.FailErr(t, "List", err)
			if len(listed) != 0 {
				t.Fatalf("expected recall omitted when excluded by workflow/runtime, got %+v", listed)
			}
			tctx := buildTurnContextFromListing("sess-1", listed)
			_, err = reg.Run(context.Background(), recall.ToolName, map[string]any{
				"record": map[string]any{"view": "scan.summary", "params": map[string]any{"scan_ids": []any{"scan-1"}}},
			}, tctx)
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
				t.Fatalf("expected RECALL_SCOPE_NOT_PERMITTED, got %v", err)
			}
		})
	}

	// (2) Generic recall remains available, but a particular scan view (scan_query) is excluded
	// via project override (coordinator) and runtime deny (worker).
	for _, tc := range []struct {
		name        string
		profileID   string
		useOverride bool
		runtimeDeny func(string) bool
	}{
		{"project_deny_coordinator", "coordinator", true, nil},
		{"runtime_deny_worker", "explore_readonly", false, func(tool string) bool { return tool == "scan_query" }},
	} {
		t.Run("partial_scan_exclusion/"+tc.name, func(t *testing.T) {
			meta, reg := newRecallAuthorityHarness(t, []sandbox.ToolProfile{stockCoordinator, stockWorker}, tc.runtimeDeny)
			ctx := context.Background()
			if tc.useOverride {
				overridden := stockCoordinator
				overridden.DenyTools = []string{"scan_query"}
				ctx = sandbox.WithSessionProfiles(ctx, []sandbox.ToolProfile{overridden})
			}
			listed, err := meta.List(ctx, platform.ToolFilter{ProfileID: tc.profileID})
			testutil.FailErr(t, "List", err)
			if len(listed) != 1 || listed[0].Name != recall.ToolName {
				t.Fatalf("listed = %+v, want [recall]", listed)
			}
			if slices.Contains(listed[0].RecallViews, "scan.findings") {
				t.Fatalf("excluded scan.findings leaked into RecallViews: %v", listed[0].RecallViews)
			}
			tctx := buildTurnContextFromListing("sess-2", listed)

			// Allowed view dispatches cleanly.
			out, err := reg.Run(ctx, recall.ToolName, map[string]any{
				"record": map[string]any{"view": "scan.summary", "params": map[string]any{"scan_ids": []any{"scan-1"}}},
			}, tctx)
			testutil.FailErr(t, "allowed scan.summary", err)
			if out == "" {
				t.Fatal("expected non-empty scan.summary output")
			}

			// Excluded view fails closed at dispatch and help.
			_, err = reg.Run(ctx, recall.ToolName, map[string]any{
				"record": map[string]any{"view": "scan.findings", "params": map[string]any{"scan_ids": []any{"scan-1"}}},
			}, tctx)
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
				t.Fatalf("excluded scan.findings err = %v, want RECALL_SCOPE_NOT_PERMITTED", err)
			}
		})
	}

	// (3) Legacy scan-only profile without generic recall: record-only projection, positive scan.summary,
	// rejected generic query, rejected history, and rejected unauthorized scan.findings.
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
		t.Run("legacy_scan_only/"+tc.name, func(t *testing.T) {
			prof, err := sandbox.ParseToolProfile([]byte(tc.yaml), sandbox.PathScopeRegistry{})
			testutil.FailErr(t, "ParseToolProfile", err)

			meta, reg := newRecallAuthorityHarness(t, []sandbox.ToolProfile{prof}, nil)
			listed, err := meta.List(context.Background(), platform.ToolFilter{ProfileID: prof.ID})
			testutil.FailErr(t, "List", err)
			if len(listed) != 1 || listed[0].Name != recall.ToolName {
				t.Fatalf("expected record-only recall offered, got %+v", listed)
			}
			if !slices.Equal(listed[0].RecallViews, []string{"scan.summary"}) {
				t.Fatalf("RecallViews = %v, want [scan.summary]", listed[0].RecallViews)
			}
			props, _ := listed[0].ArgsSchema["properties"].(map[string]any)
			for _, forbidden := range []string{"query", "history", "window", "widen", "limit"} {
				if _, exists := props[forbidden]; exists {
					t.Fatalf("record-only schema must omit %q, got %+v", forbidden, props)
				}
			}

			tctx := buildTurnContextFromListing("sess-3", listed)
			// Authorized scan.summary succeeds.
			out, err := reg.Run(context.Background(), recall.ToolName, map[string]any{
				"record": map[string]any{"view": "scan.summary", "params": map[string]any{"scan_ids": []any{"scan-1"}}},
			}, tctx)
			testutil.FailErr(t, "authorized scan.summary", err)
			if out == "" {
				t.Fatal("expected non-empty scan.summary output")
			}

			// Generic query, history, and unauthorized scan.findings all fail closed.
			for _, bad := range []struct {
				label string
				args  map[string]any
			}{
				{"generic query", map[string]any{"query": "scan-1"}},
				{"history", map[string]any{"history": map[string]any{"search": "scan"}}},
				{"unauthorized scan.findings", map[string]any{"record": map[string]any{"view": "scan.findings", "params": map[string]any{"scan_ids": []any{"scan-1"}}}}},
			} {
				_, err := reg.Run(context.Background(), recall.ToolName, bad.args, tctx)
				var rej *toolrejection.ToolReject
				if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
					t.Fatalf("%s err = %v, want RECALL_SCOPE_NOT_PERMITTED", bad.label, err)
				}
			}
		})
	}
}
