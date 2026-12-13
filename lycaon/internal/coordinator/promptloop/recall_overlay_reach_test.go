package promptloop_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	testRetiredSummaryOp  = "retired_summary_op"
	testRetiredFindingsOp = "retired_findings_op"
)

type overlayRecallHarness struct {
	rt               *toolhost.Runtime
	policy           toolpolicy.Engine
	svc              *recall.Service
	profiles         []sandbox.ToolProfile
	store            *storetest.Fixture
	scanSummaryCalls int
	scanFindingCalls int
}

func newOverlayRecallHarness(t *testing.T, packYAML map[string]string) *overlayRecallHarness {
	t.Helper()
	if _, live := toolcontract.Lookup(testRetiredSummaryOp); live {
		t.Fatalf("premise failed: %s must be absent from live toolcontract", testRetiredSummaryOp)
	}
	if _, live := toolcontract.Lookup(testRetiredFindingsOp); live {
		t.Fatalf("premise failed: %s must be absent from live toolcontract", testRetiredFindingsOp)
	}

	dir := t.TempDir()
	stock, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "DiscoverStockContent", err)

	packRoot := filepath.Join(dir, "legacy-overlay")
	testutil.FailErr(t, "mkdir pack", os.MkdirAll(packRoot, 0o755))
	man := "manifest_version: 1\nid: acme/legacy-overlay\nname: acme/legacy-overlay\nversion: 1.0.0\ncompatibility:\n  extension_api: \"^1.0.0\"\n"
	testutil.FailErr(t, "write manifest", os.WriteFile(filepath.Join(packRoot, "extension.yaml"), []byte(man), 0o644))
	for rel, body := range packYAML {
		p := filepath.Join(packRoot, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir rel", os.MkdirAll(filepath.Dir(p), 0o755))
		testutil.FailErr(t, "write rel", os.WriteFile(p, []byte(body), 0o644))
	}
	loadedMan, err := extpacks.LoadManifest(packRoot)
	testutil.FailErr(t, "LoadManifest", err)
	pc, err := extpacks.InventoryPack(extpacks.Pack{ID: "acme/legacy-overlay", Root: extpacks.OnDisk(packRoot)}, loadedMan)
	testutil.FailErr(t, "InventoryPack", err)
	pc.Kind = extpacks.PackKindPath

	desired := extpacks.EmptyDesired()
	desired.Packs = []extpacks.DesiredPack{{ID: "acme/legacy-overlay"}}
	eff := extpacks.Resolve(t.Context(), extpacks.ResolveInput{
		Packs:   append(append([]extpacks.PackContent(nil), stock...), pc),
		Desired: desired,
	})

	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	testutil.FailErr(t, "LoadToolProfilesWithCatalog", err)

	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)

	h := &overlayRecallHarness{profiles: profiles, store: sessionStore}
	svc := recall.NewService(sqlDB, dir)
	h.svc = svc
	reg := svc.RecordRegistry()
	testutil.FailErr(t, "register retired.summary", reg.Register(recall.ViewSpec{
		Name:        "retired.summary",
		Operation:   testRetiredSummaryOp,
		Description: "Read retired summary.",
		ParamsSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{"cursor": map[string]any{"type": "string"}},
			"additionalProperties": false,
		},
		Handler: func(_ context.Context, _ recall.Caller, params map[string]any) (*recall.RecordResult, error) {
			h.scanSummaryCalls++
			return &recall.RecordResult{
				View:   "retired.summary",
				Status: "ok",
				Data:   map[string]any{"summary": "clean", "cursor": params["cursor"]},
				NextRequest: &recall.RecordContinuation{
					Record: recall.RecordRequest{View: "retired.summary", Params: map[string]any{"cursor": "p2"}},
				},
			}, nil
		},
	}))
	testutil.FailErr(t, "register retired.findings", reg.Register(recall.ViewSpec{
		Name:        "retired.findings",
		Operation:   testRetiredFindingsOp,
		Description: "Read retired findings.",
		ParamsSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cursor":  map[string]any{"type": "string"},
				"save_as": map[string]any{"type": "string"},
			},
			"additionalProperties": false,
		},
		Handler: func(_ context.Context, _ recall.Caller, _ map[string]any) (*recall.RecordResult, error) {
			h.scanFindingCalls++
			return &recall.RecordResult{View: "retired.findings", Status: "ok", Data: map[string]any{"findings": []any{}}}, nil
		},
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(reg))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })

	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		ConfigRoot: filepath.Join("..", "..", ".."),
		Catalog:    eff,
	})
	testutil.FailErr(t, "toolhost.NewRuntime", err)
	h.rt = rt
	schemas, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load schemas", err)
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(rt.Registry, svc))
	def, _ := rt.Registry.Definition(recall.ToolName)
	def.Meta.ArgsSchema = schemas[recall.ToolName].ArgsSchema
	testutil.FailErr(t, "publish recall schema", rt.Registry.RegisterDefinition(def))
	rt.Executor.Metadata.SetToolSchemas(schemas)

	h.policy = toolpolicy.NewEngine(toolpolicy.EngineDeps{
		ToolLister:       rt.Executor.Metadata,
		ProjectRootCount: func(context.Context, *api.Session) int { return 1 },
		ProjectChat:      func(context.Context, *api.Session) bool { return true },
	})
	return h
}

func (h *overlayRecallHarness) runWorkerCall(
	t *testing.T,
	sess *api.Session,
	profileID string,
	call api.ToolCall,
) (api.InvocationStatus, *api.InvocationFailure, string, []modelcall.ToolSpec) {
	t.Helper()
	rec := newRecordingRecorder()
	llmClient := &sequentialLLMClient{
		completions: []*modelcall.Completion{
			{ToolCalls: []api.ToolCall{call}},
			{Content: "Done"},
		},
	}
	deps := promptloop.StoreDeps(h.store)
	deps.Context.Policy = h.policy
	deps.Context.ProjectRootCount = func(context.Context, *api.Session) int { return 1 }
	deps.Context.HostFacts = func(_ context.Context, _ *api.Session) (prompts.HostFacts, error) {
		return prompts.HostFacts{SessionMode: string(api.SessionModeAgent), Profiles: h.profiles, RootCount: 1}, nil
	}
	deps.Context.Tools, deps.Tools.Invocations = h.rt.Registry, rec
	deps.Context.Limits = loopTestLimits(2)
	deps.Model.LLM = llmClient

	_, err := promptloop.NewPromptLoopForTest(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, History: userHistory("Inspect retired records"), ProfileID: profileID,
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{
				SessionID: sess.ID, ProjectID: sess.ProjectID, ParentSessionID: sess.ParentSessionID,
			},
		},
	})
	testutil.FailErr(t, "run prompt loop", err)
	_, settlement := rec.only(t)
	var offered []modelcall.ToolSpec
	if len(llmClient.requests) > 0 {
		offered = llmClient.requests[0].Tools
	}
	return settlement.Status, settlement.Failure, settlement.Output, offered
}

func findOfferedTool(specs []modelcall.ToolSpec, name string) (modelcall.ToolSpec, bool) {
	for _, s := range specs {
		if s.Name == name {
			return s, true
		}
	}
	return modelcall.ToolSpec{}, false
}

func newChildSession(t *testing.T, st *storetest.Fixture) *api.Session {
	t.Helper()
	rootSess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create root", err)
	child, err := st.Sessions.CreateChild(t.Context(), rootSess, api.SpawnChildRequest{AgentType: "repo-researcher"})
	testutil.FailErr(t, "create child", err)
	reloaded, err := st.Sessions.Get(t.Context(), child.ID)
	testutil.FailErr(t, "reload child", err)
	return reloaded
}

func TestLegacyInstalledOverlayEffectiveReachAndForcedCalls(t *testing.T) {
	h := newOverlayRecallHarness(t, map[string]string{
		"tools/profiles/legacy_overlay_base.yaml": "id: legacy_overlay_base\ntools:\n  recall: sticky\n",
	})
	sess := newChildSession(t, h.store)

	recordOnlyProf := sandbox.ToolProfile{
		ID:               "legacy_scan_reader",
		Tools:            map[string]bool{"recall": true},
		StickyTools:      map[string]bool{"recall": true},
		RecallViewGrants: map[string]bool{"retired.summary": true},
		RecallViewDenies: map[string]bool{"retired.findings": true},
		RecallRecordOnly: true,
	}
	wholeDeniedProf := sandbox.ToolProfile{
		ID:               "legacy_recall_denied",
		Tools:            map[string]bool{},
		DenyTools:        []string{"recall"},
		RecallViewGrants: map[string]bool{"retired.summary": true},
	}
	h.rt.Boundary.SetProfileSource(func(_ context.Context, sessionID string) []sandbox.ToolProfile {
		if sessionID == sess.ID {
			return []sandbox.ToolProfile{recordOnlyProf, wholeDeniedProf}
		}
		return nil
	})

	// 1. Allowed retired view succeeds and offered schema is projected to record-only.
	status, failure, output, offered := h.runWorkerCall(t, sess, "legacy_scan_reader", api.ToolCall{
		ID: "call-allow", Name: recall.ToolName,
		Arguments: map[string]any{"record": map[string]any{"view": "retired.summary"}},
	})
	if status != api.InvocationStatusCompleted || failure != nil {
		t.Fatalf("allowed retired.summary failed: status=%s failure=%+v", status, failure)
	}
	if h.scanSummaryCalls != 1 || !strings.Contains(output, `"summary":"clean"`) {
		t.Fatalf("expected retired.summary execution, calls=%d output=%s", h.scanSummaryCalls, output)
	}
	recallSpec, ok := findOfferedTool(offered, recall.ToolName)
	if !ok {
		t.Fatal("expected record-only recall to be offered")
	}
	props, _ := recallSpec.Schema["properties"].(map[string]any)
	if _, hasRecord := props["record"]; !hasRecord || len(props) != 1 {
		t.Fatalf("expected record-only projected schema, got properties=%v", props)
	}

	// 2. Forced query, history, and widen calls are refused in record-only mode.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"forced_query", map[string]any{"query": "handle:read#1"}},
		{"forced_history", map[string]any{"history": map[string]any{"through_ord": 1}}},
		{"forced_widen", map[string]any{"query": "foo", "widen": "project"}},
	} {
		st, fail, _, _ := h.runWorkerCall(t, sess, "legacy_scan_reader", api.ToolCall{
			ID: "call-" + tc.name, Name: recall.ToolName, Arguments: tc.args,
		})
		if st != api.InvocationStatusFailed || fail == nil || fail.Code != "RECALL_SCOPE_NOT_PERMITTED" {
			t.Fatalf("%s: expected RECALL_SCOPE_NOT_PERMITTED failed, got status=%s fail=%+v", tc.name, st, fail)
		}
	}

	// 3. Help listing exposes only authorized retired.summary; help detail for denied
	// retired.findings, direct dispatch, replay continuation, and save_as are denied.
	stHelp, failHelp, outHelp, _ := h.runWorkerCall(t, sess, "legacy_scan_reader", api.ToolCall{
		ID: "call-help", Name: recall.ToolName,
		Arguments: map[string]any{"record": map[string]any{"view": "help"}},
	})
	if stHelp != api.InvocationStatusCompleted || failHelp != nil {
		t.Fatalf("help listing failed: status=%s fail=%+v", stHelp, failHelp)
	}
	var helpParsed map[string]any
	testutil.FailErr(t, "unmarshal help", json.Unmarshal([]byte(outHelp), &helpParsed))
	if !strings.Contains(outHelp, "retired.summary") || strings.Contains(outHelp, "retired.findings") {
		t.Fatalf("help must list retired.summary and omit denied retired.findings: %s", outHelp)
	}

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"help_detail_denied", map[string]any{"record": map[string]any{"view": "help", "params": map[string]any{"view": "retired.findings"}}}},
		{"direct_denied", map[string]any{"record": map[string]any{"view": "retired.findings"}}},
		{"replay_continuation_denied", map[string]any{"record": map[string]any{"view": "retired.findings", "params": map[string]any{"cursor": "p2"}}}},
		{"export_save_as_denied", map[string]any{"record": map[string]any{"view": "retired.findings", "params": map[string]any{"save_as": "out.json"}}}},
	} {
		st, fail, _, _ := h.runWorkerCall(t, sess, "legacy_scan_reader", api.ToolCall{
			ID: "call-" + tc.name, Name: recall.ToolName, Arguments: tc.args,
		})
		if st != api.InvocationStatusFailed || fail == nil || fail.Code != "RECALL_SCOPE_NOT_PERMITTED" {
			t.Fatalf("%s: expected RECALL_SCOPE_NOT_PERMITTED, got status=%s fail=%+v", tc.name, st, fail)
		}
	}
	if h.scanFindingCalls != 0 {
		t.Fatalf("denied retired.findings must never invoke handler, got %d", h.scanFindingCalls)
	}

	// 4. Whole-successor denial omits recall and blocks forced record/help/query calls.
	stDen, failDen, _, offeredDen := h.runWorkerCall(t, sess, "legacy_recall_denied", api.ToolCall{
		ID: "call-whole-deny", Name: recall.ToolName,
		Arguments: map[string]any{"record": map[string]any{"view": "retired.summary"}},
	})
	if _, hasRecall := findOfferedTool(offeredDen, recall.ToolName); hasRecall {
		t.Fatal("whole-successor deny must not offer recall")
	}
	if stDen != api.InvocationStatusFailed || failDen == nil {
		t.Fatalf("forced call under whole-successor deny must fail, got status=%s fail=%+v", stDen, failDen)
	}
	if h.scanSummaryCalls != 1 {
		t.Fatalf("whole-successor deny must not invoke retired.summary, calls=%d", h.scanSummaryCalls)
	}
}

func TestTwoProjectsSameProfileIDIsolatedThroughPromptLoop(t *testing.T) {
	h := newOverlayRecallHarness(t, map[string]string{
		"tools/profiles/legacy_overlay_base.yaml": "id: legacy_overlay_base\ntools:\n  recall: sticky\n",
	})
	projA := sandbox.ToolProfile{
		ID:               "worker_readonly",
		Tools:            map[string]bool{"recall": true},
		StickyTools:      map[string]bool{"recall": true},
		RecallViewGrants: map[string]bool{"retired.summary": true},
		RecallRecordOnly: true,
	}
	projB := sandbox.ToolProfile{
		ID:               "worker_readonly",
		Tools:            map[string]bool{"recall": true},
		StickyTools:      map[string]bool{"recall": true},
		RecallViewGrants: map[string]bool{"retired.findings": true},
		RecallViewDenies: map[string]bool{"retired.summary": true},
		RecallRecordOnly: false,
	}

	sessA := newChildSession(t, h.store)
	sessB := newChildSession(t, h.store)
	h.rt.Boundary.SetProfileSource(func(_ context.Context, sessionID string) []sandbox.ToolProfile {
		switch sessionID {
		case sessA.ID:
			return []sandbox.ToolProfile{projA}
		case sessB.ID:
			return []sandbox.ToolProfile{projB}
		default:
			return nil
		}
	})

	// Project A (same profileID "worker_readonly"): record-only retired.summary, forced query denied.
	stA, failA, _, offeredA := h.runWorkerCall(t, sessA, "worker_readonly", api.ToolCall{
		ID: "call-a-allow", Name: recall.ToolName,
		Arguments: map[string]any{"record": map[string]any{"view": "retired.summary"}},
	})
	if stA != api.InvocationStatusCompleted || failA != nil {
		t.Fatalf("project A retired.summary failed: status=%s fail=%+v", stA, failA)
	}
	specA, ok := findOfferedTool(offeredA, recall.ToolName)
	if !ok {
		t.Fatal("project A must offer recall")
	}
	if propsA, _ := specA.Schema["properties"].(map[string]any); len(propsA) != 1 {
		t.Fatalf("project A must project record-only schema, got %v", propsA)
	}
	stAQ, failAQ, _, _ := h.runWorkerCall(t, sessA, "worker_readonly", api.ToolCall{
		ID: "call-a-query", Name: recall.ToolName,
		Arguments: map[string]any{"query": "handle:read#1"},
	})
	if stAQ != api.InvocationStatusFailed || failAQ == nil || failAQ.Code != "RECALL_SCOPE_NOT_PERMITTED" {
		t.Fatalf("project A forced query must fail with RECALL_SCOPE_NOT_PERMITTED, got status=%s fail=%+v", stAQ, failAQ)
	}

	// Project B (same profileID "worker_readonly"): full recall schema, retired.summary denied, retired.findings allowed.
	stBDen, failBDen, _, offeredB := h.runWorkerCall(t, sessB, "worker_readonly", api.ToolCall{
		ID: "call-b-deny", Name: recall.ToolName,
		Arguments: map[string]any{"record": map[string]any{"view": "retired.summary"}},
	})
	if stBDen != api.InvocationStatusFailed || failBDen == nil || failBDen.Code != "RECALL_SCOPE_NOT_PERMITTED" {
		t.Fatalf("project B retired.summary must fail with RECALL_SCOPE_NOT_PERMITTED, got status=%s fail=%+v", stBDen, failBDen)
	}
	specB, ok := findOfferedTool(offeredB, recall.ToolName)
	if !ok {
		t.Fatal("project B must offer recall")
	}
	propsB, _ := specB.Schema["properties"].(map[string]any)
	if _, hasQuery := propsB["query"]; !hasQuery {
		t.Fatalf("project B must retain full recall schema with query, got %v", propsB)
	}
	stBAllow, failBAllow, _, _ := h.runWorkerCall(t, sessB, "worker_readonly", api.ToolCall{
		ID: "call-b-allow", Name: recall.ToolName,
		Arguments: map[string]any{"record": map[string]any{"view": "retired.findings"}},
	})
	if stBAllow != api.InvocationStatusCompleted || failBAllow != nil {
		t.Fatalf("project B retired.findings failed: status=%s fail=%+v", stBAllow, failBAllow)
	}
}
