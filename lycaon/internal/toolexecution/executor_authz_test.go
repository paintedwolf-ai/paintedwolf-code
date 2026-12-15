package toolexecution_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/authzcontext/authztest"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubPolicy struct {
	decision *platform.PolicyDecision
}

func (s stubPolicy) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	return s.decision, nil
}

func testApprovalStore(t *testing.T) *settings.ApprovalStore {
	t.Helper()
	tmp := t.TempDir()
	stageApprovals(t, settings.ApprovalEffectAsk)
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	return store
}

func TestExecutorSilentAutoAllowEmitsNoAuthzEvent(t *testing.T) {
	ledgerStore := authztest.NewStore(t, "sess-auto")
	rec := authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: ledgerStore}}
	reg := tools.NewDefaultRegistry()
	if err := reg.Register("read", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "ok", nil
	}); err != nil {
		testutil.FailErr(t, "reg.Register failed", err)
	}
	exec := toolexecution.NewExecutor(stubPolicy{decision: &platform.PolicyDecision{Allowed: true}}, reg, "implement")
	exec.Approvals.SetAuthzRecorder(rec)
	_, err := exec.Invoke(context.Background(), "read", map[string]any{"path": "foo.go"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-auto",
			Agent: "implement"},
	})
	if err != nil {
		testutil.FailErr(t, "invoke", err)
	}
	rows, err := ledgerStore.ListEvents(t.Context(), "sess-auto")
	testutil.FailErr(t, "list events", err)
	if len(rows) != 0 {
		t.Fatalf("silent auto-allow emitted %d authorization events", len(rows))
	}
}

func TestExecutorPolicyBlockEmitsToolDenied(t *testing.T) {
	ledgerStore := authztest.NewStore(t, "sess-deny")
	rec := authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: ledgerStore}}
	reg := tools.NewDefaultRegistry()
	if err := reg.Register("write", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "ok", nil
	}); err != nil {
		testutil.FailErr(t, "reg.Register failed", err)
	}
	exec := toolexecution.NewExecutor(stubPolicy{decision: &platform.PolicyDecision{
		Blocked:     true,
		RejectCode:  "TOOL_PROFILE_DENIED",
		BlockReason: "TOOL_PROFILE_DENIED",
	}}, reg, "implement")
	exec.Approvals.SetAuthzRecorder(rec)
	_, err := exec.Invoke(context.Background(), "write", map[string]any{"path": "x.go", "content": "x"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-deny",
			Agent: "implement"},
	})
	if err == nil {
		t.Fatal("expected policy block")
	}
	rows, err := ledgerStore.ListEvents(context.Background(), "sess-deny")
	if err != nil {
		testutil.FailErr(t, "list events", err)
	}
	if len(rows) != 1 {
		t.Fatalf("policy deny emitted %d authorization events, want 1", len(rows))
	}
	if rows[0].Action != authzcontext.EventActionToolDenied {
		t.Fatalf("action = %q", rows[0].Action)
	}
	if rows[0].ResolvedBy != authzcontext.ResolvedBySystemDeny {
		t.Fatalf("resolved_by = %q", rows[0].ResolvedBy)
	}
}

func TestApprovalGateAutoAllow(t *testing.T) {
	store := testApprovalStore(t)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	res, err := gate.Evaluate(context.Background(), hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "read",
		},
		Scope: hitl.ActionScope{
			SessionID:  "sess-gate",
			ProjectDir: t.TempDir(),
		},
	})
	if err != nil {
		testutil.FailErr(t, "evaluate", err)
	}
	if !res.AutoApproved() {
		t.Fatalf("expected auto-approve at balanced, got %+v", res)
	}
}

// A model's tool call is the agent's effect, never the requesting person's:
// the owner sees no caller even when the request that started the turn had one.
func TestAgentToolCallsCarryNoRequestCaller(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	var sawCaller, invoked bool
	testutil.FailErr(t, "register read owner", reg.Register("read", func(ctx context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		invoked = true
		_, sawCaller = people.Caller(ctx)
		return "ok", nil
	}))
	exec := toolexecution.NewExecutor(stubPolicy{decision: &platform.PolicyDecision{Allowed: true}}, reg, "implement")
	ctx := people.WithCaller(context.Background(), people.Person{ID: "person-1", Role: api.PersonRoleOwner})
	if _, ok := people.Caller(ctx); !ok {
		t.Fatal("fixture request carries no caller")
	}
	_, err := exec.Invoke(ctx, "read", map[string]any{"path": "foo.go"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-caller", Agent: "implement"},
	})
	testutil.FailErr(t, "invoke", err)
	if !invoked || sawCaller {
		t.Fatalf("owner invoked=%v saw the request caller=%v", invoked, sawCaller)
	}
}

func newProductionRecallExecutor(t *testing.T, profiles []sandbox.ToolProfile, runtimeDeny func(string) bool, profileSource func(context.Context, string) []sandbox.ToolProfile) *toolexecution.Executor {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "recall-executor-authority.db")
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
	turnAuth := native.TurnReachRecordAuthorizer(recallSvc.RecordRegistry())
	recallSvc.SetRecordAuthorizer(turnAuth)
	// Operation gate enforces the exact same turn authority (fail-closed), never an always-succeed stub.
	recallSvc.SetRecordOperationGate(func(ctx context.Context, caller recall.Caller, view, op string, _ map[string]any) error {
		if !turnAuth(ctx, caller, view) {
			return &recall.ErrRecordDenied{View: view, Reason: "view denied by turn authority"}
		}
		if runtimeDeny != nil && (runtimeDeny(recall.ToolName) || runtimeDeny(op)) {
			return &recall.ErrRecordDenied{View: view, Reason: "operation denied by workflow/runtime policy"}
		}
		return nil
	})

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(reg, recallSvc))
	schemas, err := toolschema.LoadBundled()
	testutil.FailErr(t, "LoadBundled schemas", err)
	if recallMeta, ok := schemas.ToolMeta(recall.ToolName); ok {
		def, _ := reg.Definition(recall.ToolName)
		def.Meta.ArgsSchema = recallMeta.ArgsSchema
		testutil.FailErr(t, "publish recall schema", reg.RegisterDefinition(def))
	}

	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
	if profileSource != nil {
		boundary.SetProfileSource(profileSource)
	}
	profilePolicy := toolprofiles.NewProfilePolicyEngine(boundary)
	if runtimeDeny != nil {
		profilePolicy.SetRuntimeToolDeny(runtimeDeny)
	}
	policy := toolexecution.NewApprovalPolicyEngine(profilePolicy, nil)
	exec := toolexecution.NewExecutor(policy, reg, "coordinator")
	exec.Metadata.SetToolSchemas(schemas)
	return exec
}

func buildTurnContextFromListing(sessionID, profileID string, listed []tools.ToolMeta) tools.ToolContext {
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
		Identity: tools.InvocationIdentity{SessionID: sessionID, Agent: profileID},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames:   offered,
			TurnOfferedToolSchemas: schemas,
			TurnRecallViews:        recallViews,
			TurnToolPlan:           toolsurface.Compile(offered, offered),
			TurnRootCountKnown:     true,
			TurnRootCount:          1,
		},
	}
}

func TestProductionExecutorRecallAuthorityListingTurnAndSchemaLossReplay(t *testing.T) {
	stockCoordinator, err := sandbox.ParseToolProfile([]byte("id: coordinator\ndescription: stock coordinator\ntools:\n  recall: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\n"), sandbox.PathScopeRegistry{})
	testutil.FailErr(t, "ParseToolProfile coordinator", err)
	stockWorker, err := sandbox.ParseToolProfile([]byte("id: explore_readonly\ndescription: stock worker\ntools:\n  recall: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\n"), sandbox.PathScopeRegistry{})
	testutil.FailErr(t, "ParseToolProfile worker", err)

	// (1) Workflow/runtime excludes recall and all scan operations despite profile grants (coordinator + worker).
	for _, profileID := range []string{"coordinator", "explore_readonly"} {
		t.Run("workflow_excludes_recall_and_scans/"+profileID, func(t *testing.T) {
			exec := newProductionRecallExecutor(t, []sandbox.ToolProfile{stockCoordinator, stockWorker}, func(tool string) bool {
				return tool == "recall" || tool == "scan_list" || tool == "scan_summary" || tool == "scan_query" || tool == "scan_compare"
			}, nil)
			listed, err := exec.Metadata.List(context.Background(), platform.ToolFilter{ProfileID: profileID})
			testutil.FailErr(t, "List", err)
			if len(listed) != 0 {
				t.Fatalf("expected recall omitted when excluded by workflow/runtime, got %+v", listed)
			}
			tctx := buildTurnContextFromListing("sess-1", profileID, listed)
			if _, err := exec.Invoke(context.Background(), recall.ToolName, map[string]any{
				"record": map[string]any{"view": "scan.summary", "params": map[string]any{"scan_ids": []any{"scan-1"}}},
			}, tctx); err == nil {
				t.Fatal("expected workflow-excluded recall to fail through production executor")
			}
		})
	}

	// (2) Generic recall available, specific scan view (scan_query) excluded via project override (coordinator)
	// and runtime deny (worker).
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
			var src func(context.Context, string) []sandbox.ToolProfile
			if tc.useOverride {
				overridden, err := sandbox.ParseToolProfile([]byte("id: coordinator\ndescription: coordinator without scan_query\ntools:\n  recall: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\ndeny_tools:\n  - scan_query\n"), sandbox.PathScopeRegistry{})
				testutil.FailErr(t, "ParseToolProfile overridden", err)
				src = func(context.Context, string) []sandbox.ToolProfile {
					return []sandbox.ToolProfile{overridden}
				}
			}
			exec := newProductionRecallExecutor(t, []sandbox.ToolProfile{stockCoordinator, stockWorker}, tc.runtimeDeny, src)
			ctx := sandbox.WithSessionID(context.Background(), "sess-2")
			listed, err := exec.Metadata.List(ctx, platform.ToolFilter{ProfileID: tc.profileID})
			testutil.FailErr(t, "List", err)
			if len(listed) != 1 || listed[0].Name != recall.ToolName {
				t.Fatalf("listed = %+v, want [recall]", listed)
			}
			if slices.Contains(listed[0].RecallViews, "scan.findings") {
				t.Fatalf("excluded scan.findings leaked into RecallViews: %v", listed[0].RecallViews)
			}
			if !slices.Contains(listed[0].RecallViews, "scan.summary") {
				t.Fatalf("expected scan.summary in RecallViews, got %v", listed[0].RecallViews)
			}
			tctx := buildTurnContextFromListing("sess-2", tc.profileID, listed)

			// Allowed view succeeds through production executor.
			out, err := exec.Invoke(ctx, recall.ToolName, map[string]any{
				"record": map[string]any{"view": "scan.summary", "params": map[string]any{"scan_ids": []any{"scan-1"}}},
			}, tctx)
			testutil.FailErr(t, "allowed scan.summary via executor", err)
			if out == "" {
				t.Fatal("expected non-empty scan.summary output")
			}

			// Excluded view fails closed through production executor.
			if _, err := exec.Invoke(ctx, recall.ToolName, map[string]any{
				"record": map[string]any{"view": "scan.findings", "params": map[string]any{"scan_ids": []any{"scan-1"}}},
			}, tctx); err == nil {
				t.Fatal("expected excluded scan.findings to fail through production executor")
			}
		})
	}

	// (3) Legacy scan-only profile without generic recall through production executor:
	// - authorized scan.summary succeeds end-to-end (does NOT fail profile.Evaluate on tool name recall)
	// - generic query, history, and unauthorized scan.findings fail closed
	// - on schema loss / replay (TurnOfferedToolSchemas == nil), generic query and history STILL fail closed!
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

			exec := newProductionRecallExecutor(t, []sandbox.ToolProfile{prof}, nil, nil)
			listed, err := exec.Metadata.List(context.Background(), platform.ToolFilter{ProfileID: prof.ID})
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

			tctx := buildTurnContextFromListing("sess-3", prof.ID, listed)
			out, err := exec.Invoke(context.Background(), recall.ToolName, map[string]any{
				"record": map[string]any{"view": "scan.summary", "params": map[string]any{"scan_ids": []any{"scan-1"}}},
			}, tctx)
			testutil.FailErr(t, "authorized scan.summary via production executor", err)
			if out == "" {
				t.Fatal("expected non-empty scan.summary output")
			}

			// Test both normal turn AND schema-loss/replay (TurnOfferedToolSchemas == nil).
			schemaLossCtx := tctx
			schemaLossCtx.Turn.TurnOfferedToolSchemas = nil
			for _, variant := range []struct {
				label string
				ctx   tools.ToolContext
			}{
				{"normal_turn", tctx},
				{"schema_loss_replay", schemaLossCtx},
			} {
				for _, bad := range []struct {
					name string
					args map[string]any
				}{
					{"generic_query", map[string]any{"query": "scan-1"}},
					{"history", map[string]any{"history": map[string]any{"search": "scan"}}},
					{"unauthorized_scan_findings", map[string]any{"record": map[string]any{"view": "scan.findings", "params": map[string]any{"scan_ids": []any{"scan-1"}}}}},
				} {
					if _, err := exec.Invoke(context.Background(), recall.ToolName, bad.args, variant.ctx); err == nil {
						t.Fatalf("%s/%s: expected rejection through production executor", variant.label, bad.name)
					}
				}
			}
		})
	}
}

func TestMetadataProjectRecallMetaRegisteredViewAuthority(t *testing.T) {
	ctx := context.Background()

	t.Run("registered_custom_view_allowed_when_wired", func(t *testing.T) {
		prof := sandbox.ToolProfile{
			ID:               "custom_record_only",
			Tools:            map[string]bool{"recall": true},
			StickyTools:      map[string]bool{"recall": true},
			RecallViewGrants: map[string]bool{"custom.registered": true},
			RecallRecordOnly: true,
		}
		exec := newProductionRecallExecutor(t, []sandbox.ToolProfile{prof}, nil, nil)
		customReg := recall.NewStockRecordRegistry()
		testutil.FailErr(t, "register custom view", customReg.Register(recall.ViewSpec{
			Name:         "custom.registered",
			Operation:    "retired_custom_op",
			Description:  "Custom registered view.",
			ParamsSchema: map[string]any{"type": "object", "additionalProperties": false},
			Handler: func(context.Context, recall.Caller, map[string]any) (*recall.RecordResult, error) {
				return &recall.RecordResult{View: "custom.registered", Status: "ok"}, nil
			},
		}))
		exec.Metadata.SetRecallRecordRegistry(customReg)
		listed, err := exec.Metadata.List(ctx, platform.ToolFilter{ProfileID: prof.ID})
		testutil.FailErr(t, "List", err)
		if len(listed) != 1 || listed[0].Name != recall.ToolName {
			t.Fatalf("expected record-only recall offered for registered custom view, got %+v", listed)
		}
		if !slices.Equal(listed[0].RecallViews, []string{"custom.registered"}) {
			t.Fatalf("RecallViews = %v, want [custom.registered]", listed[0].RecallViews)
		}
		props, ok := listed[0].ArgsSchema["properties"].(map[string]any)
		if !ok || len(props) == 0 {
			t.Fatalf("expected non-empty record-only ArgsSchema properties, got %+v", listed[0].ArgsSchema)
		}
		recordProp, hasRecord := props["record"].(map[string]any)
		if !hasRecord || recordProp["type"] != "object" {
			t.Fatalf("record-only custom view must expose a usable object record property, got %+v", props["record"])
		}
		if _, hasQuery := props["query"]; hasQuery {
			t.Fatalf("record-only custom view must not expose generic query property: %+v", props)
		}
		if _, hasHistory := props["history"]; hasHistory {
			t.Fatalf("record-only custom view must not expose generic history property: %+v", props)
		}
	})

	t.Run("unregistered_only_fails_closed", func(t *testing.T) {
		prof := sandbox.ToolProfile{
			ID:               "stale_unregistered",
			Tools:            map[string]bool{"recall": true},
			StickyTools:      map[string]bool{"recall": true},
			RecallViewGrants: map[string]bool{"stale.unregistered": true},
			RecallRecordOnly: true,
		}
		exec := newProductionRecallExecutor(t, []sandbox.ToolProfile{prof}, nil, nil)
		listed, err := exec.Metadata.List(ctx, platform.ToolFilter{ProfileID: prof.ID})
		testutil.FailErr(t, "List", err)
		if len(listed) != 0 {
			t.Fatalf("unregistered-only grant must not advertise recall, got %+v", listed)
		}
	})

	t.Run("mixed_valid_and_unknown_drops_unknown", func(t *testing.T) {
		prof := sandbox.ToolProfile{
			ID:               "mixed_grants",
			Tools:            map[string]bool{"recall": true},
			StickyTools:      map[string]bool{"recall": true},
			RecallViewGrants: map[string]bool{"scan.summary": true, "stale.unregistered": true},
			RecallRecordOnly: true,
		}
		exec := newProductionRecallExecutor(t, []sandbox.ToolProfile{prof}, nil, nil)
		listed, err := exec.Metadata.List(ctx, platform.ToolFilter{ProfileID: prof.ID})
		testutil.FailErr(t, "List", err)
		if len(listed) != 1 || !slices.Equal(listed[0].RecallViews, []string{"scan.summary"}) {
			t.Fatalf("expected only registered scan.summary offered, got %+v", listed)
		}
	})

	t.Run("denied_view_omits_record_only_recall", func(t *testing.T) {
		prof, err := sandbox.ParseToolProfile([]byte(
			"id: denied_record_only\ndescription: legacy scan_summary granted then denied\ntools:\n  scan_summary: sticky\ndeny_tools:\n  - scan_summary\n",
		), sandbox.PathScopeRegistry{})
		testutil.FailErr(t, "ParseToolProfile", err)
		exec := newProductionRecallExecutor(t, []sandbox.ToolProfile{prof}, nil, nil)
		listed, err := exec.Metadata.List(ctx, platform.ToolFilter{ProfileID: prof.ID})
		testutil.FailErr(t, "List", err)
		if len(listed) != 0 {
			t.Fatalf("denied record-only view must omit recall, got %+v", listed)
		}
	})

	t.Run("runtime_deny_of_last_record_only_grant_never_widens_to_generic_recall", func(t *testing.T) {
		prof, err := sandbox.ParseToolProfile([]byte(
			"id: scan_summary_only\ndescription: legacy scan_summary record-only profile\ntools:\n  scan_summary: sticky\n",
		), sandbox.PathScopeRegistry{})
		testutil.FailErr(t, "ParseToolProfile", err)
		exec := newProductionRecallExecutor(t, []sandbox.ToolProfile{prof}, func(tool string) bool {
			return tool == "scan_summary"
		}, nil)
		listed, err := exec.Metadata.List(ctx, platform.ToolFilter{ProfileID: prof.ID})
		testutil.FailErr(t, "List", err)
		if len(listed) != 0 {
			t.Fatalf("runtime deny of last record-only grant must omit recall rather than widening to generic recall, got %+v", listed)
		}
		tctx := buildTurnContextFromListing("sess-runtime-deny", prof.ID, listed)
		if _, err := exec.Invoke(ctx, recall.ToolName, map[string]any{"query": "anything"}, tctx); err == nil {
			t.Fatal("expected generic recall query to be rejected when last record-only grant is runtime-denied")
		}
		if _, err := exec.Invoke(ctx, recall.ToolName, map[string]any{
			"record": map[string]any{"view": "scan.summary", "params": map[string]any{"scan_ids": []any{"scan-1"}}},
		}, tctx); err == nil {
			t.Fatal("expected runtime-denied scan.summary to be rejected")
		}
	})

	t.Run("deferred_live_op_omitted_while_generic_recall_preserved", func(t *testing.T) {
		prof, err := sandbox.ParseToolProfile([]byte(
			"id: worker_deferred\ndescription: generic recall with deferred terminal_snapshot\ntools:\n  recall: sticky\n  terminal_snapshot: true\nrecall_views: [scan.summary]\n",
		), sandbox.PathScopeRegistry{})
		testutil.FailErr(t, "ParseToolProfile", err)
		exec := newProductionRecallExecutor(t, []sandbox.ToolProfile{prof}, nil, nil)
		customReg := recall.NewStockRecordRegistry()
		testutil.FailErr(t, "register live op view", customReg.Register(recall.ViewSpec{
			Name:         "ext.terminal_snapshot",
			Operation:    "terminal_snapshot",
			Description:  "Live deferred terminal snapshot view.",
			ParamsSchema: map[string]any{"type": "object", "additionalProperties": false},
			Handler: func(context.Context, recall.Caller, map[string]any) (*recall.RecordResult, error) {
				return &recall.RecordResult{View: "ext.terminal_snapshot", Status: "ok"}, nil
			},
		}))
		exec.Metadata.SetRecallRecordRegistry(customReg)
		listed, err := exec.Metadata.List(ctx, platform.ToolFilter{ProfileID: prof.ID})
		testutil.FailErr(t, "List", err)
		var recallMeta *tools.ToolMeta
		for i := range listed {
			if listed[i].Name == recall.ToolName {
				recallMeta = &listed[i]
				break
			}
		}
		if recallMeta == nil {
			t.Fatalf("expected generic recall offered, got %+v", listed)
		}
		if slices.Contains(recallMeta.RecallViews, "ext.terminal_snapshot") {
			t.Fatalf("deferred ext.terminal_snapshot must not be stamped into RecallViews: %v", recallMeta.RecallViews)
		}
		if !slices.Contains(recallMeta.RecallViews, "scan.summary") {
			t.Fatalf("expected scan.summary in RecallViews, got %v", recallMeta.RecallViews)
		}
		props, _ := recallMeta.ArgsSchema["properties"].(map[string]any)
		if _, hasQuery := props["query"]; !hasQuery {
			t.Fatalf("expected generic recall query property preserved, got %+v", props)
		}
	})
}

func TestImplementRoutingProfileCommandDenialProjectsThroughExecutorMetadata(t *testing.T) {
	ctx := context.Background()
	plan, err := prompts.CompileSurfacePlan("implement_routing", 1)
	testutil.FailErr(t, "CompileSurfacePlan implement_routing", err)

	reg := tools.NewDefaultRegistry()
	for _, name := range plan.ImmediateNames() {
		toolName := name
		testutil.FailErr(t, "register "+toolName, reg.Register(toolName, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return "ok", nil
		}))
	}
	schemas, err := toolschema.LoadBundled()
	testutil.FailErr(t, "LoadBundled schemas", err)

	stockProfiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	deniedProfiles := make([]sandbox.ToolProfile, len(stockProfiles))
	copy(deniedProfiles, stockProfiles)
	for i := range deniedProfiles {
		if deniedProfiles[i].ID == prompts.CoordinatorProfileID {
			deniedProfiles[i].DenyTools = append(slices.Clone(deniedProfiles[i].DenyTools), "command")
		}
	}

	projectViaProductionMetadata := func(t *testing.T, profiles []sandbox.ToolProfile, runtimeDeny func(string) bool) (prompts.Reader, []string) {
		t.Helper()
		boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
		profilePolicy := toolprofiles.NewProfilePolicyEngine(boundary)
		if runtimeDeny != nil {
			profilePolicy.SetRuntimeToolDeny(runtimeDeny)
		}
		exec := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(profilePolicy, nil), reg, prompts.CoordinatorProfileID)
		exec.Metadata.SetToolSchemas(schemas)

		listed, err := exec.Metadata.List(ctx, platform.ToolFilter{
			SurfaceID:        "implement_routing",
			ProfileID:        prompts.CoordinatorProfileID,
			ProjectRootCount: 1,
		})
		testutil.FailErr(t, "exec.Metadata.List", err)
		offered := make([]string, 0, len(listed))
		for _, m := range listed {
			offered = append(offered, m.Name)
		}
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  profiles,
			RootCount: 1,
			HasGit:    true,
		}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			SurfaceID: "implement_routing",
			Plan:      plan,
			Offered:   offered,
		})
		testutil.FailErr(t, "prompts.NewReader", err)
		return reader, offered
	}

	allowedReader, allowedOffered := projectViaProductionMetadata(t, stockProfiles, nil)
	if !slices.Contains(allowedOffered, "command") ||
		allowedReader.Facts()["has_file_tools"] != true ||
		allowedReader.Facts()["profile_has_command"] != true {
		t.Fatalf("allowed stock coordinator: offered_command=%t has_file_tools=%v profile_has_command=%v, want true/true/true",
			slices.Contains(allowedOffered, "command"), allowedReader.Facts()["has_file_tools"], allowedReader.Facts()["profile_has_command"])
	}

	profileDeniedReader, profileDeniedOffered := projectViaProductionMetadata(t, deniedProfiles, nil)
	if slices.Contains(profileDeniedOffered, "command") ||
		profileDeniedReader.Facts()["has_file_tools"] != false ||
		profileDeniedReader.Facts()["profile_has_command"] != false {
		t.Fatalf("profile-denied command: offered_command=%t has_file_tools=%v profile_has_command=%v, want false/false/false",
			slices.Contains(profileDeniedOffered, "command"), profileDeniedReader.Facts()["has_file_tools"], profileDeniedReader.Facts()["profile_has_command"])
	}

	runtimeDeniedReader, runtimeDeniedOffered := projectViaProductionMetadata(t, stockProfiles, func(tool string) bool { return tool == "command" })
	if slices.Contains(runtimeDeniedOffered, "command") ||
		runtimeDeniedReader.Facts()["has_file_tools"] != false ||
		runtimeDeniedReader.Facts()["profile_has_command"] != false {
		t.Fatalf("runtime-denied command: offered_command=%t has_file_tools=%v profile_has_command=%v, want false/false/false",
			slices.Contains(runtimeDeniedOffered, "command"), runtimeDeniedReader.Facts()["has_file_tools"], runtimeDeniedReader.Facts()["profile_has_command"])
	}
}

func TestRootlessRecallListingKeepsOnlyGeneralAccess(t *testing.T) {
	for _, cfg := range []struct {
		name, settings string
		generic        bool
	}{
		{"general", "tools:\n  recall: sticky\nrecall_views: [held.call, worker.history, shared.findings, scan.list]\n", true},
		{"translated", "tools:\n  held_result: sticky\n", false},
	} {
		t.Run(cfg.name, func(t *testing.T) {
			profile, err := sandbox.ParseToolProfile([]byte("id: coordinator\ndescription: root authority\n"+cfg.settings), sandbox.PathScopeRegistry{})
			testutil.FailErr(t, "profile", err)
			exec := newProductionRecallExecutor(t, []sandbox.ToolProfile{profile}, nil, nil)
			attached, err := exec.Metadata.List(t.Context(), platform.ToolFilter{ProfileID: profile.ID, ProjectRootCount: 1})
			testutil.FailErr(t, "attached listing", err)
			if len(attached) != 1 || !slices.Contains(attached[0].RecallViews, "held.call") {
				t.Fatalf("missing attached view: %+v", attached)
			}
			rootless, err := exec.Metadata.List(t.Context(), platform.ToolFilter{ProfileID: profile.ID, Rootless: true})
			testutil.FailErr(t, "rootless listing", err)
			if cfg.generic {
				if len(rootless) != 1 || rootless[0].Name != "recall" || len(rootless[0].RecallViews) != 0 {
					t.Fatalf("expected general recall only: %+v", rootless)
				}
			} else if len(rootless) != 0 {
				t.Fatalf("unusable record-only schema: %+v", rootless)
			}
		})
	}
}
