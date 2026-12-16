package promptloop_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extensionstate"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessioncatalog "github.com/lycaon/lycaon/internal/session/catalog"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/testutil/extstatetest"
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
	store            *store.Repositories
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

	eff, view := buildOverlayCatalogView(t, "acme/legacy-overlay", packYAML)
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)

	h := &overlayRecallHarness{profiles: view.ToolProfiles, store: sessionStore}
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
					Record: recallargs.RecordRequest{View: "retired.summary", Params: map[string]any{"cursor": "p2"}},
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
	recallMeta, ok := schemas.ToolMeta(recall.ToolName)
	if !ok {
		t.Fatal("recall schema missing")
	}
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(rt.Registry, svc))
	def, _ := rt.Registry.Definition(recall.ToolName)
	def.Meta.ArgsSchema = recallMeta.ArgsSchema
	testutil.FailErr(t, "publish recall schema", rt.Registry.RegisterDefinition(def))
	rt.Executor.Metadata.SetToolSchemas(schemas)
	rt.Executor.Metadata.SetListingProfile(rt.Boundary.WithListingProfile)
	rt.Executor.Metadata.SetRecallRecordRegistry(svc.RecordRegistry())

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
) (api.InvocationStatus, *api.InvocationFailure, string, []tools.ToolMeta) {
	t.Helper()
	rec, res, offered := h.executeWorkerCall(t, sess, profileID, call)
	_, settlement := rec.only(t)
	var toolOutput string
	if res != nil {
		toolOutput = res.Content
	}
	return settlement.Status, settlement.Failure, toolOutput, offered
}

func (h *overlayRecallHarness) executeWorkerCall(
	t *testing.T,
	sess *api.Session,
	profileID string,
	call api.ToolCall,
) (*recordingRecorder, *api.ToolResult, []tools.ToolMeta) {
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
	var offered []tools.ToolMeta
	var toolRes *api.ToolResult
	if len(llmClient.requests) > 0 {
		offered = llmClient.requests[0].Tools
	}
	if len(llmClient.requests) > 1 {
		for _, m := range llmClient.requests[1].Messages {
			if m.Role == api.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == call.ID {
				toolRes = m.ToolResult
			}
		}
	}
	return rec, toolRes, offered
}

func findOfferedTool(metas []tools.ToolMeta, name string) (tools.ToolMeta, bool) {
	for _, m := range metas {
		if m.Name == name {
			return m, true
		}
	}
	return tools.ToolMeta{}, false
}

func assertRecallScopeDenied(t *testing.T, label string, st api.InvocationStatus, fail *api.InvocationFailure) {
	t.Helper()
	if st != api.InvocationStatusError || fail == nil || fail.Class != "host_rejection" || fail.Code != "RECALL_SCOPE_NOT_PERMITTED" {
		t.Fatalf("%s: expected error/host_rejection/RECALL_SCOPE_NOT_PERMITTED, got status=%s fail=%+v", label, st, fail)
	}
}

func assertRecordOnlySchemaRejected(t *testing.T, label string, st api.InvocationStatus, fail *api.InvocationFailure) {
	t.Helper()
	if st != api.InvocationStatusRejected || fail == nil || fail.Class != "host_rejection" || fail.Code != "TOOL_ARGS_INVALID" {
		t.Fatalf("%s: expected rejected/host_rejection/TOOL_ARGS_INVALID, got status=%s fail=%+v", label, st, fail)
	}
}

func newChildSession(t *testing.T, st *store.Repositories) *api.Session {
	t.Helper()
	rootSess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create root", err)
	child, err := st.Sessions.CreateChild(t.Context(), rootSess, api.SpawnChildRequest{AgentType: "repo-researcher"})
	testutil.FailErr(t, "create child", err)
	reloaded, err := st.Sessions.Get(t.Context(), child.ID)
	testutil.FailErr(t, "reload child", err)
	return reloaded
}

// TestSyntheticRetiredProfileEffectiveReachAndForcedCalls exercises the
// post-retirement record-only and denied-view gates using synthetic operations
// absent from live toolcontract and pretranslated sandbox.ToolProfile fixtures.
func TestSyntheticRetiredProfileEffectiveReachAndForcedCalls(t *testing.T) {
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
	findingsAllowedProf := sandbox.ToolProfile{
		ID:               "legacy_findings_allowed",
		Tools:            map[string]bool{"recall": true},
		StickyTools:      map[string]bool{"recall": true},
		RecallViewGrants: map[string]bool{"retired.findings": true},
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
			return []sandbox.ToolProfile{recordOnlyProf, findingsAllowedProf, wholeDeniedProf}
		}
		return nil
	})

	// 1. Allowed retired view succeeds and offered schema is projected to record-only.
	status, failure, output, offered := h.runWorkerCall(t, sess, "legacy_scan_reader", api.ToolCall{
		ID: "call-allow", Name: recall.ToolName,
		Args: map[string]any{"record": map[string]any{"view": "retired.summary"}},
	})
	if status != api.InvocationStatusCompleted || failure != nil {
		t.Fatalf("allowed retired.summary failed: status=%s failure=%+v", status, failure)
	}
	if h.scanSummaryCalls != 1 || !strings.Contains(output, `"summary":"clean"`) {
		t.Fatalf("expected retired.summary execution, calls=%d output=%s", h.scanSummaryCalls, output)
	}
	recallMeta, ok := findOfferedTool(offered, recall.ToolName)
	if !ok {
		t.Fatal("expected record-only recall to be offered")
	}
	props, _ := recallMeta.ArgsSchema["properties"].(map[string]any)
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
			ID: "call-" + tc.name, Name: recall.ToolName, Args: tc.args,
		})
		assertRecordOnlySchemaRejected(t, tc.name, st, fail)
	}

	// 3. Help listing exposes only authorized retired.summary; help detail for denied
	// retired.findings, direct dispatch, replay continuation, and synthetic save_as
	// param (distinct from real CT07 export) are denied by view authority, while the
	// exact same four record requests succeed under an authorized profile.
	stHelp, failHelp, outHelp, _ := h.runWorkerCall(t, sess, "legacy_scan_reader", api.ToolCall{
		ID: "call-help", Name: recall.ToolName,
		Args: map[string]any{"record": map[string]any{"view": "help"}},
	})
	if stHelp != api.InvocationStatusCompleted || failHelp != nil {
		t.Fatalf("help listing failed: status=%s fail=%+v", stHelp, failHelp)
	}
	var helpParsed map[string]any
	testutil.FailErr(t, "unmarshal help", json.Unmarshal([]byte(outHelp), &helpParsed))
	if !strings.Contains(outHelp, "retired.summary") || strings.Contains(outHelp, "retired.findings") {
		t.Fatalf("help must list retired.summary and omit denied retired.findings: %s", outHelp)
	}

	findingsCases := []struct {
		name           string
		args           map[string]any
		wantDispatch   bool
		wantOutputPart string
	}{
		{"help_detail", map[string]any{"record": map[string]any{"view": "help", "params": map[string]any{"view": "retired.findings"}}}, false, `"retired.findings"`},
		{"direct", map[string]any{"record": map[string]any{"view": "retired.findings"}}, true, `"findings":[]`},
		{"replay_continuation", map[string]any{"record": map[string]any{"view": "retired.findings", "params": map[string]any{"cursor": "p2"}}}, true, `"findings":[]`},
		{"synthetic_save_as", map[string]any{"record": map[string]any{"view": "retired.findings", "params": map[string]any{"save_as": "out.json"}}}, true, `"findings":[]`},
	}
	for _, tc := range findingsCases {
		st, fail, _, _ := h.runWorkerCall(t, sess, "legacy_scan_reader", api.ToolCall{
			ID: "call-denied-" + tc.name, Name: recall.ToolName, Args: tc.args,
		})
		assertRecallScopeDenied(t, "denied_"+tc.name, st, fail)
	}
	if h.scanFindingCalls != 0 {
		t.Fatalf("denied retired.findings must never invoke handler, got %d", h.scanFindingCalls)
	}
	// Paired positive control: identical record requests succeed when retired.findings is granted.
	wantDispatches := 0
	for _, tc := range findingsCases {
		st, fail, out, _ := h.runWorkerCall(t, sess, "legacy_findings_allowed", api.ToolCall{
			ID: "call-allowed-" + tc.name, Name: recall.ToolName, Args: tc.args,
		})
		if st != api.InvocationStatusCompleted || fail != nil {
			t.Fatalf("allowed_%s failed: status=%s fail=%+v", tc.name, st, fail)
		}
		if !strings.Contains(out, tc.wantOutputPart) {
			t.Fatalf("allowed_%s output missing %s: %s", tc.name, tc.wantOutputPart, out)
		}
		if tc.wantDispatch {
			wantDispatches++
		}
	}
	if h.scanFindingCalls != wantDispatches {
		t.Fatalf("allowed retired.findings handler calls = %d, want %d", h.scanFindingCalls, wantDispatches)
	}

	// 4. Whole-successor denial omits recall and rejects forced record calls pre-ledger.
	recDen, resDen, offeredDen := h.executeWorkerCall(t, sess, "legacy_recall_denied", api.ToolCall{
		ID: "call-whole-deny", Name: recall.ToolName,
		Args: map[string]any{"record": map[string]any{"view": "retired.summary"}},
	})
	if _, hasRecall := findOfferedTool(offeredDen, recall.ToolName); hasRecall {
		t.Fatal("whole-successor deny must not offer recall")
	}
	recDen.mu.Lock()
	begunCount := len(recDen.begun)
	recDen.mu.Unlock()
	if begunCount != 0 {
		t.Fatalf("whole-successor deny must reject before opening ledger receipt, begun=%d", begunCount)
	}
	if resDen == nil || resDen.Outcome != api.ToolResultOutcomeRejected || len(resDen.Codes) == 0 || resDen.Codes[0] != "TOOL_NOT_OFFERED" {
		t.Fatalf("forced call under whole-successor deny expected rejected/TOOL_NOT_OFFERED, got %+v", resDen)
	}
	if h.scanSummaryCalls != 1 {
		t.Fatalf("whole-successor deny must not invoke retired.summary, calls=%d", h.scanSummaryCalls)
	}
}

// TestSyntheticTwoSessionsSameProfileIDIsolatedThroughPromptLoop verifies
// per-session profile isolation for synthetic pretranslated profiles.
func TestSyntheticTwoSessionsSameProfileIDIsolatedThroughPromptLoop(t *testing.T) {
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

	// Session A: record-only retired.summary, forced query denied.
	stA, failA, _, offeredA := h.runWorkerCall(t, sessA, "worker_readonly", api.ToolCall{
		ID: "call-a-allow", Name: recall.ToolName,
		Args: map[string]any{"record": map[string]any{"view": "retired.summary"}},
	})
	if stA != api.InvocationStatusCompleted || failA != nil {
		t.Fatalf("session A retired.summary failed: status=%s fail=%+v", stA, failA)
	}
	specA, ok := findOfferedTool(offeredA, recall.ToolName)
	if !ok {
		t.Fatal("session A must offer recall")
	}
	if propsA, _ := specA.ArgsSchema["properties"].(map[string]any); len(propsA) != 1 {
		t.Fatalf("session A must project record-only schema, got %v", propsA)
	}
	stAQ, failAQ, _, _ := h.runWorkerCall(t, sessA, "worker_readonly", api.ToolCall{
		ID: "call-a-query", Name: recall.ToolName,
		Args: map[string]any{"query": "handle:read#1"},
	})
	assertRecordOnlySchemaRejected(t, "sessionA_forced_query", stAQ, failAQ)

	// Session B (same profileID): full recall schema, retired.summary denied, retired.findings allowed.
	stBDen, failBDen, _, offeredB := h.runWorkerCall(t, sessB, "worker_readonly", api.ToolCall{
		ID: "call-b-deny", Name: recall.ToolName,
		Args: map[string]any{"record": map[string]any{"view": "retired.summary"}},
	})
	assertRecallScopeDenied(t, "sessionB_denied_summary", stBDen, failBDen)
	specB, ok := findOfferedTool(offeredB, recall.ToolName)
	if !ok {
		t.Fatal("session B must offer recall")
	}
	propsB, _ := specB.ArgsSchema["properties"].(map[string]any)
	if _, hasQuery := propsB["query"]; !hasQuery {
		t.Fatalf("session B must retain full recall schema with query, got %v", propsB)
	}
	stBAllow, failBAllow, _, _ := h.runWorkerCall(t, sessB, "worker_readonly", api.ToolCall{
		ID: "call-b-allow", Name: recall.ToolName,
		Args: map[string]any{"record": map[string]any{"view": "retired.findings"}},
	})
	if stBAllow != api.InvocationStatusCompleted || failBAllow != nil {
		t.Fatalf("session B retired.findings failed: status=%s fail=%+v", stBAllow, failBAllow)
	}
}

func buildOverlayCatalogView(t *testing.T, packID string, packYAML map[string]string) (*extpacks.EffectiveCatalog, *catalogview.View) {
	t.Helper()
	dir := t.TempDir()
	stock, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "DiscoverStockContent", err)

	packRoot := filepath.Join(dir, "overlay")
	testutil.FailErr(t, "mkdir pack", os.MkdirAll(packRoot, 0o755))
	man := "manifest_version: 1\nid: " + packID + "\nname: " + packID + "\nversion: 1.0.0\ncompatibility:\n  extension_api: \"^1.0.0\"\n"
	testutil.FailErr(t, "write manifest", os.WriteFile(filepath.Join(packRoot, "extension.yaml"), []byte(man), 0o644))
	for rel, body := range packYAML {
		p := filepath.Join(packRoot, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir rel", os.MkdirAll(filepath.Dir(p), 0o755))
		testutil.FailErr(t, "write rel", os.WriteFile(p, []byte(body), 0o644))
	}
	loadedMan, err := extpacks.LoadManifest(packRoot)
	testutil.FailErr(t, "LoadManifest", err)
	pc, err := extpacks.InventoryPack(extpacks.Pack{ID: packID, Root: extpacks.OnDisk(packRoot)}, loadedMan)
	testutil.FailErr(t, "InventoryPack", err)
	pc.Kind = extpacks.PackKindPath

	desired := extpacks.EmptyDesired()
	desired.Packs = []extpacks.DesiredPack{{ID: packID}}
	eff := extpacks.Resolve(t.Context(), extpacks.ResolveInput{
		Packs:   append(append([]extpacks.PackContent(nil), stock...), pc),
		Desired: desired,
	})
	view, err := catalogview.Build(t.Context(), configlayout.FindModuleRoot(), eff)
	testutil.FailErr(t, "catalogview.Build "+packID, err)
	return eff, view
}

// TestDistinctProjectsSameProfileIDCatalogViewsIsolation exercises two distinct
// project IDs sharing the same profile ID with two real catalogview.Build
// overlay catalogs routed via a test viewsByProject resolver (real installed
// session/catalog.Service resolution is covered at integration).
func TestDistinctProjectsSameProfileIDCatalogViewsIsolation(t *testing.T) {
	const (
		projectA  = "proj-alpha"
		projectB  = "proj-beta"
		profileID = "shared_overlay_profile"
	)

	effA, viewA := buildOverlayCatalogView(t, "acme/proj-a-overlay", map[string]string{
		"tools/profiles/shared_overlay_profile.yaml": strings.Join([]string{
			"id: " + profileID,
			"tools:",
			"  recall: sticky",
			"  source_history: sticky",
			"deny_tools:",
			"  - worker_history",
		}, "\n") + "\n",
	})
	_, viewB := buildOverlayCatalogView(t, "acme/proj-b-overlay", map[string]string{
		"tools/profiles/shared_overlay_profile.yaml": strings.Join([]string{
			"id: " + profileID,
			"tools:",
			"  recall: sticky",
			"  worker_history: sticky",
			"deny_tools:",
			"  - source_history",
		}, "\n") + "\n",
	})

	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	store := storetest.New(t, projectA, projectB)
	rootA, err := store.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projectA)
	testutil.FailErr(t, "create rootA", err)
	rootB, err := store.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projectB)
	testutil.FailErr(t, "create rootB", err)
	sessA, err := store.Sessions.Get(t.Context(), rootA.ID)
	testutil.FailErr(t, "reload sessA", err)
	sessB, err := store.Sessions.Get(t.Context(), rootB.ID)
	testutil.FailErr(t, "reload sessB", err)
	if sessA.ProjectID != projectA || sessB.ProjectID != projectB || sessA.ProjectID == sessB.ProjectID {
		t.Fatalf("expected distinct projects, got A=%q B=%q", sessA.ProjectID, sessB.ProjectID)
	}
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessA.ID, projectA, dir)
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessB.ID, projectB, dir)

	sourceCalls, workerCalls := 0, 0
	svc := recall.NewService(sqlDB, dir)
	testutil.FailErr(t, "bind domain views", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		SourceHistory: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			sourceCalls++
			return `{"mode":"lines","rows":[]}`, nil
		},
		WorkerHistory: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			workerCalls++
			return `{"worker":"scout","messages":[],"rounds":[]}`, nil
		},
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })

	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		ConfigRoot: filepath.Join("..", "..", ".."),
		Catalog:    effA,
	})
	testutil.FailErr(t, "toolhost.NewRuntime", err)
	schemas, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load schemas", err)
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(rt.Registry, svc))
	rt.Executor.Metadata.SetToolSchemas(schemas)

	// Test resolver mapping persisted session.ProjectID to its built catalogview.View.
	viewsByProject := map[string]*catalogview.View{projectA: viewA, projectB: viewB}
	rt.Boundary.SetProfileSource(func(ctx context.Context, sessionID string) []sandbox.ToolProfile {
		s, getErr := store.Sessions.Get(ctx, sessionID)
		if getErr != nil || s == nil {
			return nil
		}
		if v := viewsByProject[s.ProjectID]; v != nil {
			return v.ToolProfiles
		}
		return nil
	})
	rt.Executor.Metadata.SetListingProfile(rt.Boundary.WithListingProfile)

	policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
		ToolLister:       rt.Executor.Metadata,
		ProjectRootCount: func(context.Context, *api.Session) int { return 1 },
		ProjectChat:      func(context.Context, *api.Session) bool { return true },
	})

	runCall := func(sess *api.Session, call api.ToolCall) (api.InvocationStatus, *api.InvocationFailure, []tools.ToolMeta) {
		rec := newRecordingRecorder()
		llmClient := &sequentialLLMClient{
			completions: []*modelcall.Completion{{ToolCalls: []api.ToolCall{call}}, {Content: "Done"}},
		}
		deps := promptloop.StoreDeps(store)
		deps.Context.Policy = policy
		deps.Context.ProjectRootCount = func(context.Context, *api.Session) int { return 1 }
		deps.Context.HostFacts = func(_ context.Context, s *api.Session) (prompts.HostFacts, error) {
			return prompts.HostFacts{SessionMode: string(api.SessionModeAgent), Profiles: viewsByProject[s.ProjectID].ToolProfiles, RootCount: 1}, nil
		}
		deps.Context.Tools, deps.Tools.Invocations = rt.Registry, rec
		deps.Context.Limits = loopTestLimits(2)
		deps.Model.LLM = llmClient
		_, runErr := promptloop.NewPromptLoopForTest(deps).Run(t.Context(), promptloop.PromptRunInput{
			SessionID: sess.ID, Session: sess, History: userHistory("Inspect project records"), ProfileID: profileID,
			ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: sess.ProjectID}},
		})
		testutil.FailErr(t, "run prompt loop", runErr)
		_, settlement := rec.only(t)
		var offered []tools.ToolMeta
		if len(llmClient.requests) > 0 {
			offered = llmClient.requests[0].Tools
		}
		return settlement.Status, settlement.Failure, offered
	}

	workerHistoryArgs := map[string]any{"record": map[string]any{"view": "worker.history", "params": map[string]any{"worker": "scout"}}}
	sourceHistoryArgs := map[string]any{"record": map[string]any{"view": "source.history"}}

	// Project A allows source.history and denies worker.history (using identical valid params).
	stA, failA, offeredA := runCall(sessA, api.ToolCall{ID: "call-a-source", Name: recall.ToolName, Args: sourceHistoryArgs})
	if stA != api.InvocationStatusCompleted || failA != nil {
		t.Fatalf("projectA source.history failed: status=%s fail=%+v", stA, failA)
	}
	if _, live := toolcontract.Lookup("source_history"); !live {
		if _, offered := findOfferedTool(offeredA, "source_history"); offered {
			t.Fatal("retired source_history must never reappear as a callable tool")
		}
	}
	if _, offered := findOfferedTool(offeredA, "worker_history"); offered {
		t.Fatal("projectA must not offer denied worker_history")
	}
	stAF, failAF, _ := runCall(sessA, api.ToolCall{ID: "call-a-worker-forced", Name: recall.ToolName, Args: workerHistoryArgs})
	assertRecallScopeDenied(t, "projectA_forced_worker_history", stAF, failAF)

	// Project B (same profileID) allows worker.history and denies source.history.
	stB, failB, offeredB := runCall(sessB, api.ToolCall{ID: "call-b-worker", Name: recall.ToolName, Args: workerHistoryArgs})
	if stB != api.InvocationStatusCompleted || failB != nil {
		t.Fatalf("projectB worker.history failed: status=%s fail=%+v", stB, failB)
	}
	if _, live := toolcontract.Lookup("worker_history"); !live {
		if _, offered := findOfferedTool(offeredB, "worker_history"); offered {
			t.Fatal("retired worker_history must never reappear as a callable tool")
		}
	}
	if _, offered := findOfferedTool(offeredB, "source_history"); offered {
		t.Fatal("projectB must not offer denied source_history")
	}
	stBF, failBF, _ := runCall(sessB, api.ToolCall{ID: "call-b-source-forced", Name: recall.ToolName, Args: sourceHistoryArgs})
	assertRecallScopeDenied(t, "projectB_forced_source_history", stBF, failBF)
	if sourceCalls != 1 || workerCalls != 1 {
		t.Fatalf("unexpected handler counts: sourceCalls=%d (want 1) workerCalls=%d (want 1)", sourceCalls, workerCalls)
	}
}

func writeProjectOverlayExtensions(t *testing.T, projectDir, body string) {
	t.Helper()
	dir := filepath.Join(projectDir, settingsoverlay.DirName())
	testutil.FailErr(t, "mkdir project overlay", os.MkdirAll(dir, 0o755))
	content := fmt.Sprintf("format: %d\n%s", extpacks.DesiredFormat, body)
	testutil.FailErr(t, "write extensions.yaml", os.WriteFile(filepath.Join(dir, "extensions.yaml"), []byte(content), 0o644))
}

func TestMain(m *testing.M) {
	gittestsetup.Enable()
	os.Exit(m.Run())
}

func installRecallOverlayPackForTest(t *testing.T, customProfileID string) {
	t.Helper()
	packDir := filepath.Join(t.TempDir(), "recall-overlay-pack")
	testutil.FailErr(t, "mkdir pack profiles", os.MkdirAll(filepath.Join(packDir, "tools", "profiles"), 0o755))
	testutil.FailErr(t, "mkdir pack guidance", os.MkdirAll(filepath.Join(packDir, "guidance"), 0o755))
	man := "manifest_version: 1\nid: acme/recall-overlay\nname: acme/recall-overlay\nversion: 1.0.0\ncompatibility:\n  extension_api: \"^1.0.0\"\n"
	testutil.FailErr(t, "write manifest", os.WriteFile(filepath.Join(packDir, "extension.yaml"), []byte(man), 0o644))
	profYAML := strings.Join([]string{
		"id: " + customProfileID,
		"tools:",
		"  recall: sticky",
		"  source_history: sticky",
		"deny_tools:",
		"  - worker_history",
	}, "\n") + "\n"
	testutil.FailErr(t, "write profile", os.WriteFile(filepath.Join(packDir, "tools", "profiles", customProfileID+".yaml"), []byte(profYAML), 0o644))
	testutil.FailErr(t, "write guidance", os.WriteFile(filepath.Join(packDir, "guidance", "custom-recall-note.md"), []byte("Project-toggleable guidance.\n"), 0o644))
	extpackstest.GitInitCommit(t, packDir)
	extpackstest.GitTag(t, packDir, "v1.0.0")
	extstatetest.Apply(t, extstatetest.Owner(t), extstatetest.DeviceScope(), extensionstate.InstallOp{
		Source:  "file://" + packDir,
		Version: "^1.0.0",
	})
}

func createPersistedChildSessionForTest(
	t *testing.T,
	ctx context.Context,
	st *store.Repositories,
	sqlDB *db.Store,
	projectID, rootDir string,
) *api.Session {
	t.Helper()
	root, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projectID)
	testutil.FailErr(t, "create root session", err)
	child, err := st.Sessions.CreateChild(ctx, root, api.SpawnChildRequest{AgentType: "repo-researcher"})
	testutil.FailErr(t, "create child session", err)
	sess, err := st.Sessions.Get(ctx, child.ID)
	testutil.FailErr(t, "reload child session", err)
	testdbseed.InsertSessionWithRoot(t, sqlDB, sess.ID, projectID, rootDir)
	return sess
}

func assertProjectScopeRefusedForUnit(t *testing.T, diags []extpacks.Diagnostic, unitID string) {
	t.Helper()
	for _, d := range diags {
		if d.Code == extpacks.DiagProjectScopeRefused && d.UnitID == unitID {
			return
		}
	}
	t.Fatalf("expected DiagProjectScopeRefused for %s, got %+v", unitID, diags)
}

// TestRealCatalogServiceDistinctProjectsSameProfileIDRecallIsolation exercises
// the production session/catalog.Service resolver across two distinct persisted
// projects sharing one installed device-scoped profile ("custom_recall_profile")
// plus a shared guidance unit ("guidance/custom-recall-note"). Project B
// disables the shared guidance unit (producing distinct project catalog
// revisions) while its attempted disable of the device-scoped tool profile is
// refused with DiagProjectScopeRefused, keeping the profile's recall grants and
// denials intact across both sessions. Also verifies a missing-profile
// fail-closed control. Opposite active per-view policies for the same profile
// ID are covered separately by TestDistinctProjectsSameProfileIDCatalogViewsIsolation.
func TestRealCatalogServiceDistinctProjectsSameProfileIDRecallIsolation(t *testing.T) {
	const (
		customProfileID   = "custom_recall_profile"
		customProfileUnit = "tools/profiles/custom_recall_profile"
		sharedGuidance    = "guidance/custom-recall-note"
	)
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	ctx := t.Context()
	moduleRoot := configlayout.FindModuleRoot()

	installRecallOverlayPackForTest(t, customProfileID)

	surfaces, err := settings.NewTrustSurfacesStoreAt(filepath.Join(t.TempDir(), "trust-surfaces.yaml"))
	testutil.FailErr(t, "NewTrustSurfacesStoreAt", err)
	testutil.FailErr(t, "enable extension config surface", surfaces.PutEnabled(map[string]bool{
		projectcontrib.SurfaceExtensionConfig: true,
	}))

	dirA := t.TempDir()
	writeProjectOverlayExtensions(t, dirA, "disabled: []\n")
	dirB := t.TempDir()
	writeProjectOverlayExtensions(t, dirB, "disabled:\n  - "+sharedGuidance+"\n  - "+customProfileUnit+"\n")

	projReg := projecttest.NewRegistry(t)
	pA, err := projecttest.CreateWithRoot(ctx, projReg, dirA)
	testutil.FailErr(t, "CreateWithRoot A", err)
	pB, err := projecttest.CreateWithRoot(ctx, projReg, dirB)
	testutil.FailErr(t, "CreateWithRoot B", err)
	if pA.ID == pB.ID {
		t.Fatalf("expected distinct project IDs, got %q", pA.ID)
	}

	sqlDB := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "store.db"))
	st := storetest.New(t, pA.ID, pB.ID)
	sessA := createPersistedChildSessionForTest(t, ctx, st, sqlDB, pA.ID, dirA)
	sessB := createPersistedChildSessionForTest(t, ctx, st, sqlDB, pB.ID, dirB)
	if sessA.ProjectID != pA.ID || sessB.ProjectID != pB.ID || sessA.ProjectID == sessB.ProjectID {
		t.Fatalf("expected distinct persisted project IDs, got A=%q B=%q", sessA.ProjectID, sessB.ProjectID)
	}

	boot, err := extpacks.ResolveCatalog(ctx, nil, nil)
	testutil.FailErr(t, "ResolveCatalog boot", err)

	catalogSvc := sessioncatalog.New(st.Sessions)
	catalogSvc.SetProjects(projReg)
	catalogSvc.Configure(moduleRoot, boot, surfaces)
	catalogSvc.SetCatalogViewCache(catalogview.NewCache(moduleRoot, slog.Default()))
	t.Cleanup(func() { catalogSvc.Stop() })

	// Verify the uncached project B resolution refuses the attempted
	// device-scoped tool profile disable with DiagProjectScopeRefused.
	rawEffB, err := extpacks.ResolveCatalog(ctx, []string{dirB}, nil)
	testutil.FailErr(t, "ResolveCatalog raw projectB", err)
	assertProjectScopeRefusedForUnit(t, rawEffB.Diagnostics, customProfileUnit)

	viewA := catalogSvc.ViewForSessionID(ctx, sessA.ID)
	viewB := catalogSvc.ViewForSessionID(ctx, sessB.ID)
	if viewA == nil || viewA.Catalog == nil || viewB == nil || viewB.Catalog == nil {
		t.Fatalf("expected resolved catalog views, got A=%+v B=%+v", viewA, viewB)
	}
	if viewA.Catalog.Revision == viewB.Catalog.Revision {
		t.Fatalf("expected distinct catalog revisions for different shared guidance overlays, got %q", viewA.Catalog.Revision)
	}
	if !viewA.Catalog.HasLoaded(sharedGuidance) || viewB.Catalog.HasLoaded(sharedGuidance) {
		t.Fatalf("expected shared guidance loaded in A and disabled in B: A=%v B=%v",
			viewA.Catalog.HasLoaded(sharedGuidance), viewB.Catalog.HasLoaded(sharedGuidance))
	}
	if !viewA.Catalog.HasLoaded(customProfileUnit) || !viewB.Catalog.HasLoaded(customProfileUnit) {
		t.Fatalf("expected device-scoped profile intact in both A and B: A=%v B=%v",
			viewA.Catalog.HasLoaded(customProfileUnit), viewB.Catalog.HasLoaded(customProfileUnit))
	}

	sourceCalls, workerCalls := 0, 0
	svc := recall.NewService(sqlDB, dirA)
	testutil.FailErr(t, "bind domain views", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		SourceHistory: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			sourceCalls++
			return `{"mode":"lines","rows":[]}`, nil
		},
		WorkerHistory: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			workerCalls++
			return `{"worker":"scout","messages":[],"rounds":[]}`, nil
		},
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })

	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{ConfigRoot: moduleRoot, Catalog: boot})
	testutil.FailErr(t, "toolhost.NewRuntime", err)
	schemas, err := toolschema.LoadSchemaDir(filepath.Join(moduleRoot, "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load schemas", err)
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(rt.Registry, svc))
	rt.Executor.Metadata.SetToolSchemas(schemas)

	// Production wiring: sessionID -> real session/catalog.Service.ViewForSessionID.
	rt.Boundary.SetProfileSource(func(callCtx context.Context, sessionID string) []sandbox.ToolProfile {
		v := catalogSvc.ViewForSessionID(callCtx, sessionID)
		if v == nil {
			return nil
		}
		return v.ToolProfiles
	})
	rt.Executor.Metadata.SetListingProfile(rt.Boundary.WithListingProfile)

	policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
		ToolLister:       rt.Executor.Metadata,
		ProjectRootCount: func(context.Context, *api.Session) int { return 1 },
		ProjectChat:      func(context.Context, *api.Session) bool { return true },
	})

	runCall := func(sess *api.Session, profileID string, call api.ToolCall) (*recordingRecorder, *api.ToolResult, []tools.ToolMeta) {
		return runRealCatalogRecallCallForTest(t, ctx, st, policy, &catalogSvc, rt.Registry, sess, profileID, call)
	}

	sourceArgs := map[string]any{"record": map[string]any{"view": "source.history"}}
	workerArgs := map[string]any{"record": map[string]any{"view": "worker.history", "params": map[string]any{"worker": "scout"}}}

	// Both distinct project sessions keep the device-scoped profile intact:
	// source.history succeeds and forced worker.history is denied in both A and B.
	for _, tc := range []struct {
		label string
		sess  *api.Session
	}{
		{"projectA", sessA},
		{"projectB", sessB},
	} {
		recAllow, _, offered := runCall(tc.sess, customProfileID, api.ToolCall{ID: tc.label + "-source", Name: recall.ToolName, Args: sourceArgs})
		_, settleAllow := recAllow.only(t)
		if settleAllow.Status != api.InvocationStatusCompleted || settleAllow.Failure != nil {
			t.Fatalf("%s source.history failed: status=%s fail=%+v", tc.label, settleAllow.Status, settleAllow.Failure)
		}
		if _, hasRecall := findOfferedTool(offered, recall.ToolName); !hasRecall {
			t.Fatalf("%s must offer recall", tc.label)
		}
		if _, live := toolcontract.Lookup("source_history"); !live {
			if _, offeredLive := findOfferedTool(offered, "source_history"); offeredLive {
				t.Fatalf("%s: retired source_history must never reappear as a callable tool", tc.label)
			}
		}
		recDeny, _, _ := runCall(tc.sess, customProfileID, api.ToolCall{ID: tc.label + "-worker-forced", Name: recall.ToolName, Args: workerArgs})
		_, settleDeny := recDeny.only(t)
		assertRecallScopeDenied(t, tc.label+"_forced_worker_history", settleDeny.Status, settleDeny.Failure)
	}

	// Missing-profile fail-closed control: recall omitted, forced call refused pre-ledger.
	recMiss, resMiss, offeredMiss := runCall(sessB, "nonexistent_profile", api.ToolCall{ID: "missing-profile-source", Name: recall.ToolName, Args: sourceArgs})
	if _, hasRecall := findOfferedTool(offeredMiss, recall.ToolName); hasRecall {
		t.Fatal("missing profile must not offer recall")
	}
	recMiss.mu.Lock()
	begunMiss := len(recMiss.begun)
	recMiss.mu.Unlock()
	if begunMiss != 0 {
		t.Fatalf("missing profile forced call must reject before opening ledger receipt, begun=%d", begunMiss)
	}
	if resMiss == nil || resMiss.Outcome != api.ToolResultOutcomeRejected || len(resMiss.Codes) == 0 || resMiss.Codes[0] != "TOOL_NOT_OFFERED" {
		t.Fatalf("missing profile forced call expected rejected/TOOL_NOT_OFFERED, got %+v", resMiss)
	}
	if sourceCalls != 2 || workerCalls != 0 {
		t.Fatalf("unexpected handler counts: sourceCalls=%d (want 2) workerCalls=%d (want 0)", sourceCalls, workerCalls)
	}
}

func runRealCatalogRecallCallForTest(
	t *testing.T,
	ctx context.Context,
	st *store.Repositories,
	policy toolpolicy.Engine,
	catalogSvc *sessioncatalog.Service,
	reg *tools.DefaultRegistry,
	sess *api.Session,
	profileID string,
	call api.ToolCall,
) (*recordingRecorder, *api.ToolResult, []tools.ToolMeta) {
	t.Helper()
	rec := newRecordingRecorder()
	llmClient := &sequentialLLMClient{
		completions: []*modelcall.Completion{{ToolCalls: []api.ToolCall{call}}, {Content: "Done"}},
	}
	deps := promptloop.StoreDeps(st)
	deps.Context.Policy = policy
	deps.Context.ProjectRootCount = func(context.Context, *api.Session) int { return 1 }
	deps.Context.HostFacts = func(hostCtx context.Context, s *api.Session) (prompts.HostFacts, error) {
		v := catalogSvc.ViewForSessionID(hostCtx, s.ID)
		var profs []sandbox.ToolProfile
		if v != nil {
			profs = v.ToolProfiles
		}
		return prompts.HostFacts{SessionMode: string(api.SessionModeAgent), Profiles: profs, RootCount: 1}, nil
	}
	deps.Context.Tools, deps.Tools.Invocations = reg, rec
	deps.Context.Limits = loopTestLimits(2)
	deps.Model.LLM = llmClient
	_, runErr := promptloop.NewPromptLoopForTest(deps).Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, History: userHistory("Inspect project records"), ProfileID: profileID,
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{
				SessionID: sess.ID, ProjectID: sess.ProjectID, ParentSessionID: sess.ParentSessionID,
			},
		},
	})
	testutil.FailErr(t, "run prompt loop", runErr)
	var offered []tools.ToolMeta
	var toolRes *api.ToolResult
	if len(llmClient.requests) > 0 {
		offered = llmClient.requests[0].Tools
	}
	if len(llmClient.requests) > 1 {
		for _, m := range llmClient.requests[1].Messages {
			if m.Role == api.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == call.ID {
				toolRes = m.ToolResult
			}
		}
	}
	return rec, toolRes, offered
}

func runPromptLoopRecallCall(
	t *testing.T,
	meta toolschema.Meta,
	isWorker bool,
	profileID string,
	loadedTools func(string) map[string]bool,
	call api.ToolCall,
) (api.InvocationStatus, *api.InvocationFailure, int) {
	t.Helper()
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	rootSess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create root session", err)
	sess := rootSess
	if isWorker {
		child, childErr := sessionStore.Sessions.CreateChild(t.Context(), rootSess, api.SpawnChildRequest{AgentType: "repo-researcher"})
		testutil.FailErr(t, "create child session", childErr)
		reloaded, getErr := sessionStore.Sessions.Get(t.Context(), child.ID)
		testutil.FailErr(t, "reload child session", getErr)
		if !reloaded.IsWorkerChild() || reloaded.ParentSessionID != rootSess.ID {
			t.Fatalf("expected persisted worker child session, got parent=%q isWorker=%v", reloaded.ParentSessionID, reloaded.IsWorkerChild())
		}
		sess = reloaded
	}
	testdbseed.InsertSessionWithRoot(t, sqlDB, sess.ID, testdbseed.DefaultProjectID, dir)

	dispatched := 0
	svc := recall.NewService(sqlDB, dir)
	testutil.FailErr(t, "bind domain views", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		SourceHistory: func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
			dispatched++
			return `{"mode":"lines","rows":[]}`, nil
		},
		WorkerHistory: func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
			dispatched++
			return `{"worker":"scout","messages":[],"rounds":[]}`, nil
		},
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })

	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		ConfigRoot: filepath.Join("..", "..", ".."),
		Catalog:    extpackstest.StockCatalog(t),
	})
	testutil.FailErr(t, "toolhost.NewRuntime", err)
	schemas, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load schemas", err)

	reg := rt.Registry
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(reg, svc))
	def, _ := reg.Definition(recall.ToolName)
	def.Meta.ArgsSchema = meta.ArgsSchema
	testutil.FailErr(t, "publish recall schema", reg.RegisterDefinition(def))
	rt.Executor.Metadata.SetToolSchemas(schemas)

	policyEngine := toolpolicy.NewEngine(toolpolicy.EngineDeps{
		ToolLister:       rt.Executor.Metadata,
		ProjectRootCount: func(context.Context, *api.Session) int { return 1 },
		ProjectChat:      func(context.Context, *api.Session) bool { return true },
	})

	rec := newRecordingRecorder()
	deps := promptloop.StoreDeps(sessionStore)
	deps.Context.Policy = policyEngine
	deps.Context.ProjectRootCount = func(context.Context, *api.Session) int { return 1 }
	deps.Context.HostFacts = func(_ context.Context, _ *api.Session) (prompts.HostFacts, error) {
		profiles, profErr := sandbox.LoadToolProfiles()
		if profErr != nil {
			return prompts.HostFacts{}, profErr
		}
		return prompts.HostFacts{SessionMode: string(api.SessionModeAgent), Profiles: profiles, RootCount: 1}, nil
	}
	deps.Context.LoadedTools = loadedTools
	deps.Context.Tools, deps.Tools.Invocations = reg, rec
	deps.Context.Limits = loopTestLimits(2)
	deps.Model.LLM = &sequentialLLMClient{completions: []*modelcall.Completion{{ToolCalls: []api.ToolCall{call}}, {Content: "Done"}}}

	_, err = promptloop.NewPromptLoopForTest(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, History: userHistory("Inspect source history"), ProfileID: profileID,
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: sess.ParentSessionID},
		},
	})
	testutil.FailErr(t, "run prompt loop", err)
	_, settlement := rec.only(t)
	return settlement.Status, settlement.Failure, dispatched
}

func TestPromptLoopEnforcesRawRecordBoundAcrossCoordinatorAndWorker(t *testing.T) {
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load recall schema", err)
	meta, ok := cfg.ToolMeta(recall.ToolName)
	if !ok {
		t.Fatal("recall schema missing")
	}

	recallOnlyLoaded := func(string) map[string]bool {
		return map[string]bool{"recall": true}
	}

	const exactPrefix = `{"view":"source.history","params":{"mode":"lines","path":"`
	const exactSuffix = `"}}`
	exactPath := strings.Repeat("a", recall.MaxRecordPayloadBytes-len(exactPrefix)-len(exactSuffix))
	exact16k := `{"record":` + exactPrefix + exactPath + exactSuffix + `}`
	over16kPlus1 := `{"record":` + exactPrefix + exactPath + "b" + exactSuffix + `}`
	overWhitespace := `{"record":{"view":"source.history","params":{` + strings.Repeat(" ", recall.MaxRecordPayloadBytes+64) + `"mode":"lines","path":"a.go"}}}`
	outerPaddedValid := `{"record":` + strings.Repeat(" ", recall.MaxRecordPayloadBytes+64) + `{"view":"source.history","params":{"mode":"lines","path":"a.go"}}}`
	workerHistCall := `{"record":{"view":"worker.history","params":{"worker":"scout"}}}`

	cases := []struct {
		name       string
		isWorker   bool
		profileID  string
		loaded     func(string) map[string]bool
		rawArgs    string
		wantCode   string
		wantAccept bool
	}{
		{"coordinator/exact-16k", false, "coordinator", recallOnlyLoaded, exact16k, "", true},
		{"coordinator/outer-padded-valid", false, "coordinator", recallOnlyLoaded, outerPaddedValid, "", true},
		{"coordinator/16k-plus-1", false, "coordinator", recallOnlyLoaded, over16kPlus1, "RECALL_RECORD_INVALID", false},
		{"coordinator/whitespace-inside-record", false, "coordinator", recallOnlyLoaded, overWhitespace, "RECALL_RECORD_INVALID", false},
		{"coordinator/worker-history-allowed", false, "coordinator", recallOnlyLoaded, workerHistCall, "", true},
		{"worker/exact-16k", true, "worker_readonly", recallOnlyLoaded, exact16k, "", true},
		{"worker/whitespace-inside-record", true, "worker_readonly", recallOnlyLoaded, overWhitespace, "RECALL_RECORD_INVALID", false},
		{"worker/ungranted-reader-denied", true, "worker_readonly", recallOnlyLoaded, workerHistCall, "RECALL_SCOPE_NOT_PERMITTED", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slot := &providerwire.StreamTool{ID: "call-" + strings.ReplaceAll(tc.name, "/", "-"), Name: recall.ToolName}
			slot.Args.WriteString(tc.rawArgs)
			calls := providerwire.CollectToolCalls(map[int]*providerwire.StreamTool{0: slot}, false, true)
			if len(calls) != 1 || calls[0].ArgsMalformed {
				t.Fatalf("CollectToolCalls failed: %+v", calls)
			}

			status, failure, dispatched := runPromptLoopRecallCall(t, meta, tc.isWorker, tc.profileID, tc.loaded, calls[0])
			if tc.wantAccept {
				if status != api.InvocationStatusCompleted || dispatched != 1 {
					t.Fatalf("expected completion with 1 dispatch, got status=%s dispatched=%d failure=%+v",
						status, dispatched, failure)
				}
				return
			}
			// Native tool-handler ToolReject refusals settle as InvocationStatusError
			// with Failure.Class == "host_rejection" (distinct from pre-handler schema
			// rejections which settle as InvocationStatusRejected).
			if status != api.InvocationStatusError || failure == nil || failure.Code != tc.wantCode || dispatched != 0 {
				t.Fatalf("expected error settlement with %s before dispatch, got status=%s dispatched=%d failure=%+v",
					tc.wantCode, status, dispatched, failure)
			}
		})
	}
}

func TestPromptLoopRawRecordBoundIsInvocationLocalAcrossSameAndRewrittenIDs(t *testing.T) {
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load recall schema", err)
	meta, ok := cfg.ToolMeta(recall.ToolName)
	if !ok {
		t.Fatal("recall schema missing")
	}
	sourceHistoryLoaded := func(string) map[string]bool {
		return map[string]bool{"recall": true, "source_history": true}
	}

	overWhitespace := `{"record":{"view":"source.history","params":{` + strings.Repeat(" ", recall.MaxRecordPayloadBytes+64) + `"mode":"lines","path":"a.go"}}}`
	validSmall := `{"record":{"view":"source.history","params":{"mode":"lines","path":"a.go"}}}`

	decodeCall := func(id, raw string) api.ToolCall {
		slot := &providerwire.StreamTool{ID: id, Name: recall.ToolName}
		slot.Args.WriteString(raw)
		calls := providerwire.CollectToolCalls(map[int]*providerwire.StreamTool{0: slot}, false, true)
		if len(calls) != 1 || calls[0].ArgsMalformed {
			t.Fatalf("CollectToolCalls(%q) failed: %+v", id, calls)
		}
		return calls[0]
	}

	assertOutcome := func(t *testing.T, isWorker bool, profileID string, call api.ToolCall, wantAccept bool) {
		t.Helper()
		status, failure, dispatched := runPromptLoopRecallCall(t, meta, isWorker, profileID, sourceHistoryLoaded, call)
		if wantAccept {
			if status != api.InvocationStatusCompleted || dispatched != 1 {
				t.Fatalf("expected completion with 1 dispatch, got status=%s dispatched=%d failure=%+v",
					status, dispatched, failure)
			}
			return
		}
		if status != api.InvocationStatusError || failure == nil || failure.Code != "RECALL_RECORD_INVALID" || dispatched != 0 {
			t.Fatalf("expected error settlement with RECALL_RECORD_INVALID before dispatch, got status=%s dispatched=%d failure=%+v",
				status, dispatched, failure)
		}
	}

	// 1. Interleaved same-ID calls decoded before dispatch in BOTH orders.
	t.Run("same-id/oversized-then-valid", func(t *testing.T) {
		overCall := decodeCall("shared-call-id", overWhitespace)
		validCall := decodeCall("shared-call-id", validSmall)
		assertOutcome(t, false, "coordinator", overCall, false)
		assertOutcome(t, true, "worker_readonly", validCall, true)
	})
	t.Run("same-id/valid-then-oversized", func(t *testing.T) {
		validCall := decodeCall("shared-call-id", validSmall)
		overCall := decodeCall("shared-call-id", overWhitespace)
		assertOutcome(t, true, "worker_readonly", validCall, true)
		assertOutcome(t, false, "coordinator", overCall, false)
	})

	// 2. Empty ID and rewritten/normalized ID after decode still enforce the raw bound.
	t.Run("empty-id-oversized", func(t *testing.T) {
		overCall := decodeCall("", overWhitespace)
		overCall.ID = "assigned-later"
		assertOutcome(t, false, "coordinator", overCall, false)
	})
	t.Run("rewritten-id-oversized", func(t *testing.T) {
		overCall := decodeCall("  orig-id  ", overWhitespace)
		overCall.ID = "normalized-id"
		assertOutcome(t, true, "worker_readonly", overCall, false)
	})
}
