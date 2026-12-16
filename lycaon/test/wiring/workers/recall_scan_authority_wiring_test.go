package workers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/extensionstate"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extstatetest"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type recallAuthorityScriptMock struct {
	mu           sync.Mutex
	workerOnly   bool
	script       []api.ToolCall
	next         int
	offeredTools []tools.ToolMeta
}

func (m *recallAuthorityScriptMock) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if m.workerOnly && !wiring.SchemaHasTool(req.Tools, "complete_leg") {
		return &modelcall.Completion{Content: "Done."}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.offeredTools == nil {
		m.offeredTools = append([]tools.ToolMeta(nil), req.Tools...)
	}
	if m.next >= len(m.script) {
		return &modelcall.Completion{Content: "Done."}, nil
	}
	call := m.script[m.next]
	m.next++
	return &modelcall.Completion{ToolCalls: []api.ToolCall{call}}, nil
}

func (m *recallAuthorityScriptMock) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	comp, err := m.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: comp.Content, ToolCalls: comp.ToolCalls, Done: true}
	close(ch)
	return ch, nil
}

func loadPersistedToolResults(t *testing.T, h *wiring.Harness, ctx context.Context, sessionID string) map[string]api.ToolResult {
	t.Helper()
	if strings.TrimSpace(sessionID) == "" {
		t.Fatal("empty session ID when loading persisted tool results")
	}
	msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "GetMessages "+sessionID, err)
	out := make(map[string]api.ToolResult)
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleTool && msg.ToolResult != nil && msg.ToolResult.ToolCallID != "" {
			out[msg.ToolResult.ToolCallID] = *msg.ToolResult
		}
	}
	return out
}

type profileOverridePack struct {
	id       string
	dir      string
	profiles []string
}

func writeProfileOverridePack(t *testing.T, id string, profiles map[string]string) *profileOverridePack {
	t.Helper()
	packDir := t.TempDir()
	manifest := "manifest_version: 1\nid: fixture/" + id + "\nname: " + id + "\nversion: 1.0.0\ncompatibility:\n  extension_api: \"^1.2.0\"\ndependencies:\n  painted-wolf/platform:\n    version: \"^1.2.0\"\n"
	testutil.FailErr(t, "write extension.yaml", os.WriteFile(filepath.Join(packDir, "extension.yaml"), []byte(manifest), 0o644))
	profDir := filepath.Join(packDir, "tools", "profiles")
	testutil.FailErr(t, "mkdir tools/profiles", os.MkdirAll(profDir, 0o755))
	names := make([]string, 0, len(profiles))
	for name, body := range profiles {
		testutil.FailErr(t, "write profile "+name, os.WriteFile(filepath.Join(profDir, name+".yaml"), []byte(body), 0o644))
		names = append(names, name)
	}
	slices.Sort(names)
	return &profileOverridePack{id: "fixture/" + id, dir: packDir, profiles: names}
}

func buildHarnessWithProfilePack(t *testing.T, pack *profileOverridePack, mock modelcall.LLMClient) *wiring.Harness {
	t.Helper()
	if pack == nil {
		return wiring.BuildForTest(t, wiring.WithLLMClient(mock))
	}
	testDir := t.TempDir()
	configDir := filepath.Join(testDir, "config")
	testutil.FailErr(t, "mkdir config", os.MkdirAll(configDir, 0o700))
	var b strings.Builder
	b.WriteString("format: 1\npacks:\n  - id: ")
	b.WriteString(pack.id)
	b.WriteString("\n    source: path:")
	b.WriteString(pack.dir)
	b.WriteString("\n    development: true\nown:\n")
	for _, name := range pack.profiles {
		b.WriteString("  tools/profiles/")
		b.WriteString(name)
		b.WriteString(": ")
		b.WriteString(pack.id)
		b.WriteString("\n")
	}
	testutil.FailErr(t, "write extensions.yaml", os.WriteFile(filepath.Join(configDir, "extensions.yaml"), []byte(b.String()), 0o600))
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	extstatetest.Apply(t, extstatetest.Owner(t), extstatetest.DeviceScope(), extensionstate.LockOp{})
	wiring.CleanupBundledRuntime(t, configDir)
	return wiring.BuildForTestAt(t, testDir, wiring.WithLLMClient(mock))
}

func seedCompleteScanWithFinding(t *testing.T, h *wiring.Harness, sess *api.Session, dir string) string {
	t.Helper()
	ctx := context.Background()
	testutil.FailErr(t, "seed main.go", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
	scanStore := scan.NewSQLStore(h.DB)
	coord := scantest.Coordinator(t, scanStore, nil)
	enqueued, err := coord.Enqueue(ctx, scan.EnqueueRequest{
		ProjectDir: dir,
		SessionID:  sess.ID,
		ScannerID:  "mock-sast",
		Categories: []api.ScanCategory{api.ScanCategorySAST},
		Trigger:    api.ScanTriggerManual,
	})
	testutil.FailErr(t, "enqueue scan", err)
	claimed, err := scanStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim scan", err)
	finding := findingstest.Finding("rule-authz", api.FindingLevelHigh, "seeded finding", "main.go", 1)
	won, err := scanStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{
		FindingsCount: 1,
		Findings:      []api.SecurityFinding{finding},
		ScannedPaths:  []string{"main.go"},
		Categories:    claimed.Categories,
	})
	testutil.FailErr(t, "complete scan", err)
	if !won {
		t.Fatal("scan claim lost")
	}
	return enqueued.ID
}

func findOfferedTool(metas []tools.ToolMeta, name string) (tools.ToolMeta, bool) {
	for _, m := range metas {
		if m.Name == name {
			return m, true
		}
	}
	return tools.ToolMeta{}, false
}

func assertRecallCompleted(t *testing.T, results map[string]api.ToolResult, callID string) api.ToolResult {
	t.Helper()
	res, ok := results[callID]
	if !ok {
		t.Fatalf("missing persisted tool result for %s in %v", callID, results)
	}
	if res.Outcome != api.ToolResultOutcomeCompleted {
		t.Fatalf("%s: outcome = %q (codes=%v), want %q (content=%q)", callID, res.Outcome, res.Codes, api.ToolResultOutcomeCompleted, res.Content)
	}
	if len(res.Codes) != 0 {
		t.Fatalf("%s: unexpected rejection codes %v on completed result", callID, res.Codes)
	}
	return res
}

func assertRecallRecordCompleted(t *testing.T, results map[string]api.ToolResult, callID, wantView, wantContains string) {
	t.Helper()
	res := assertRecallCompleted(t, results, callID)
	start, end := strings.Index(res.Content, "{"), strings.LastIndex(res.Content, "}")
	if start < 0 || end < start {
		t.Fatalf("%s: expected JSON record envelope, got %q", callID, res.Content)
	}
	var payload struct {
		Record *struct {
			View string          `json:"view"`
			Data json.RawMessage `json:"data"`
		} `json:"record"`
	}
	if err := json.Unmarshal([]byte(res.Content[start:end+1]), &payload); err != nil || payload.Record == nil || payload.Record.View != wantView {
		t.Fatalf("%s: expected successful %q record envelope, got %q (err=%v)", callID, wantView, res.Content, err)
	}
	if wantContains != "" && !strings.Contains(string(payload.Record.Data), wantContains) {
		t.Fatalf("%s: %q data missing %q: %s", callID, wantView, wantContains, string(payload.Record.Data))
	}
}

func assertRecallRejectedWithCode(t *testing.T, results map[string]api.ToolResult, callID string, allowedCodes ...string) {
	t.Helper()
	res, ok := results[callID]
	if !ok {
		t.Fatalf("missing persisted tool result for %s in %v", callID, results)
	}
	if res.Outcome != api.ToolResultOutcomeRejected {
		t.Fatalf("%s: outcome = %q (codes=%v), want %q (content=%q)", callID, res.Outcome, res.Codes, api.ToolResultOutcomeRejected, res.Content)
	}
	matched := false
	for _, code := range res.Codes {
		if slices.Contains(allowedCodes, code) {
			matched = true
			break
		}
	}
	if !matched {
		t.Fatalf("%s: persisted codes = %v, want at least one of %v (content=%q)", callID, res.Codes, allowedCodes, res.Content)
	}
}

func runProductionCoordinatorScanScript(t *testing.T, pack *profileOverridePack, buildCalls func(scanID string) []api.ToolCall) ([]tools.ToolMeta, map[string]api.ToolResult, string) {
	t.Helper()
	mock := &recallAuthorityScriptMock{}
	h := buildHarnessWithProfilePack(t, pack, mock)
	ctx := context.Background()
	dir := t.TempDir()
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create coordinator session", err)
	scanID := seedCompleteScanWithFinding(t, h, sess, dir)
	mock.script = buildCalls(scanID)
	if _, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Check scan status."); err != nil {
		testutil.FailErr(t, "Submissions.Prompt", err)
	}
	mock.mu.Lock()
	offered := append([]tools.ToolMeta(nil), mock.offeredTools...)
	mock.mu.Unlock()
	results := loadPersistedToolResults(t, h, ctx, sess.ID)
	return offered, results, scanID
}

func runProductionWorkerScanScript(t *testing.T, pack *profileOverridePack, buildCalls func(scanID string) []api.ToolCall) ([]tools.ToolMeta, map[string]api.ToolResult, string) {
	t.Helper()
	mock := &recallAuthorityScriptMock{workerOnly: true}
	h := buildHarnessWithProfilePack(t, pack, mock)
	ctx := context.Background()
	dir := t.TempDir()
	parent, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create parent session", err)
	scanID := seedCompleteScanWithFinding(t, h, parent, dir)
	mock.script = buildCalls(scanID)
	task := api.WorkerTask{
		ParentSessionID: parent.ID,
		Prompt:          "Check scan status.",
		Brief:           "scan authority wiring fixture",
		AgentType:       orchestration.ProfileRepoResearcher,
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeRead},
	}
	testutil.FailErr(t, "worker defaults", worker.ApplyEnqueueDefaults(
		&task, project.ProjectScope{ProjectID: parent.ProjectID, WorkspacePath: dir}, worker.DefaultWorkersConfig(),
	))
	jobID, err := h.Workers.Queue.Enqueue(ctx, task)
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := h.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
		ProjectID: parent.ProjectID, ExecutionTarget: api.ExecutionTargetLocal, ClaimedBy: "recall-scan-authority-test",
	})
	testutil.FailErr(t, "claim worker", err)
	if claimed == nil || claimed.ID != jobID {
		t.Fatalf("claimed job = %+v, want enqueued job %s", claimed, jobID)
	}
	_, err = wiring.WiringWorkerExecutor(h).Execute(ctx, *claimed, worker.RunContextForTask(*claimed, dir))
	testutil.FailErr(t, "worker Execute", err)

	reloaded, ok := h.Workers.Tasks.Get(jobID)
	if !ok || reloaded == nil || reloaded.ID != jobID || strings.TrimSpace(reloaded.ChildSessionID) == "" {
		t.Fatalf("reload worker task %s: ok=%v task=%+v", jobID, ok, reloaded)
	}
	childSess, err := h.Store.Sessions.Get(ctx, reloaded.ChildSessionID)
	testutil.FailErr(t, "get child session", err)
	if childSess == nil || childSess.ParentSessionID != parent.ID {
		t.Fatalf("child session %s parent mismatch: %+v (want parent %s)", reloaded.ChildSessionID, childSess, parent.ID)
	}
	mock.mu.Lock()
	offered := append([]tools.ToolMeta(nil), mock.offeredTools...)
	mock.mu.Unlock()
	results := loadPersistedToolResults(t, h, ctx, reloaded.ChildSessionID)
	return offered, results, scanID
}

func scanSummaryCall(id, scanID string) api.ToolCall {
	return api.ToolCall{
		ID:   id,
		Name: "recall",
		Args: map[string]any{"record": map[string]any{"view": "scan.summary", "params": map[string]any{"scan_ids": []any{scanID}}}},
	}
}

func scanFindingsCall(id, scanID string) api.ToolCall {
	return api.ToolCall{
		ID:   id,
		Name: "recall",
		Args: map[string]any{"record": map[string]any{"view": "scan.findings", "params": map[string]any{"scan_ids": []any{scanID}}}},
	}
}

func assertRecordOnlySchemaAgreement(t *testing.T, meta tools.ToolMeta, wantViews []string) {
	t.Helper()
	if !slices.Equal(meta.RecallViews, wantViews) {
		t.Fatalf("RecallViews = %v, want %v", meta.RecallViews, wantViews)
	}
	props, _ := meta.ArgsSchema["properties"].(map[string]any)
	if _, hasRecord := props["record"]; !hasRecord {
		t.Fatalf("record-only schema missing record property: %+v", props)
	}
	for _, forbidden := range []string{"query", "history", "window", "widen", "limit"} {
		if _, exists := props[forbidden]; exists {
			t.Fatalf("record-only schema must omit %q, got %+v", forbidden, props)
		}
	}
}

func assertFullRecallSchemaAgreement(t *testing.T, meta tools.ToolMeta) {
	t.Helper()
	props, _ := meta.ArgsSchema["properties"].(map[string]any)
	for _, required := range []string{"record", "query", "history"} {
		if _, exists := props[required]; !exists {
			t.Fatalf("full recall schema missing %q: %+v", required, props)
		}
	}
}

func TestProductionWorkflowAssemblyAndActualOperationGateRecallScanAuthority(t *testing.T) {
	genericQueryCall := api.ToolCall{
		ID:   "call-generic-query",
		Name: "recall",
		Args: map[string]any{"query": "rule-authz"},
	}
	historyCall := api.ToolCall{
		ID:   "call-history",
		Name: "recall",
		Args: map[string]any{"history": map[string]any{"through_ord": 1}},
	}

	// Unrestricted baseline proves the seeded scan, finding, generic query, and
	// history requests all succeed so denials below reflect authority, not bad fixtures.
	t.Run("authorized_baseline_valid_targets", func(t *testing.T) {
		offered, results, scanID := runProductionCoordinatorScanScript(t, nil, func(scanID string) []api.ToolCall {
			return []api.ToolCall{
				scanSummaryCall("call-summary", scanID),
				scanFindingsCall("call-findings", scanID),
				genericQueryCall,
				historyCall,
			}
		})
		meta, ok := findOfferedTool(offered, "recall")
		if !ok {
			t.Fatalf("expected recall offered, got %v", wiring.SortedToolNamesFromMeta(offered))
		}
		assertFullRecallSchemaAgreement(t, meta)
		if !slices.Contains(meta.RecallViews, "scan.summary") || !slices.Contains(meta.RecallViews, "scan.findings") {
			t.Fatalf("expected scan.summary and scan.findings in RecallViews, got %v", meta.RecallViews)
		}
		assertRecallRecordCompleted(t, results, "call-summary", "scan.summary", scanID)
		assertRecallRecordCompleted(t, results, "call-findings", "scan.findings", "rule-authz")
		assertRecallCompleted(t, results, genericQueryCall.ID)
		assertRecallCompleted(t, results, historyCall.ID)
	})

	t.Run("partial_scan_exclusion_coordinator_and_worker", func(t *testing.T) {
		packDir := writeProfileOverridePack(t, "partial-scan-deny", map[string]string{
			"coordinator":      "id: coordinator\ndescription: coordinator without scan.findings\ncommand_effects: [read_only]\ntools:\n  recall: sticky\n  skills_read: sticky\nrecall_views: [scan.list, scan.summary, scan.compare]\n",
			"explore_readonly": "id: explore_readonly\ndescription: worker without scan.findings\ncommand_effects: [read_only]\ntools:\n  recall: sticky\n  complete_leg: sticky\n  skills_read: sticky\nrecall_views: [scan.list, scan.summary, scan.compare]\n",
		})
		for _, tc := range []struct {
			name        string
			run         func(*testing.T, *profileOverridePack, func(string) []api.ToolCall) ([]tools.ToolMeta, map[string]api.ToolResult, string)
			deniedCodes []string
		}{
			{"coordinator", runProductionCoordinatorScanScript, []string{"COORDINATOR_TOOL_DENIED"}},
			{"worker", runProductionWorkerScanScript, []string{"TOOL_PROFILE_DENIED"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				offered, results, scanID := tc.run(t, packDir, func(scanID string) []api.ToolCall {
					return []api.ToolCall{
						scanSummaryCall("call-summary", scanID),
						scanFindingsCall("call-findings", scanID),
					}
				})
				meta, ok := findOfferedTool(offered, "recall")
				if !ok {
					t.Fatalf("expected recall offered, got %v", wiring.SortedToolNamesFromMeta(offered))
				}
				assertFullRecallSchemaAgreement(t, meta)
				if slices.Contains(meta.RecallViews, "scan.findings") {
					t.Fatalf("denied scan.findings leaked into offered RecallViews: %v", meta.RecallViews)
				}
				if !slices.Contains(meta.RecallViews, "scan.summary") {
					t.Fatalf("expected scan.summary in offered RecallViews: %v", meta.RecallViews)
				}
				assertRecallRecordCompleted(t, results, "call-summary", "scan.summary", scanID)
				assertRecallRejectedWithCode(t, results, "call-findings", tc.deniedCodes...)
				t.Logf("role=%s denied scan.findings persisted codes=%v", tc.name, results["call-findings"].Codes)
			})
		}
	})

	t.Run("excluded_recall_and_scans_coordinator_and_worker", func(t *testing.T) {
		packDir := writeProfileOverridePack(t, "deny-all-recall-scans", map[string]string{
			"coordinator":      "id: coordinator\ndescription: coordinator without recall or scans\ncommand_effects: [read_only]\ntools:\n  ask_user: sticky\n  skills_read: sticky\ndeny_tools:\n  - recall\n",
			"explore_readonly": "id: explore_readonly\ndescription: worker without recall or scans\ncommand_effects: [read_only]\ntools:\n  complete_leg: sticky\n  skills_read: sticky\ndeny_tools:\n  - recall\n",
		})
		for _, tc := range []struct {
			name string
			run  func(*testing.T, *profileOverridePack, func(string) []api.ToolCall) ([]tools.ToolMeta, map[string]api.ToolResult, string)
		}{
			{"coordinator", runProductionCoordinatorScanScript},
			{"worker", runProductionWorkerScanScript},
		} {
			t.Run(tc.name, func(t *testing.T) {
				offered, results, _ := tc.run(t, packDir, func(scanID string) []api.ToolCall {
					return []api.ToolCall{scanSummaryCall("call-summary", scanID)}
				})
				if _, ok := findOfferedTool(offered, "recall"); ok {
					t.Fatalf("expected recall omitted when excluded, got %v", wiring.SortedToolNamesFromMeta(offered))
				}
				assertRecallRejectedWithCode(t, results, "call-summary", "TOOL_NOT_OFFERED")
			})
		}
	})

	t.Run("view_only_without_generic_recall", func(t *testing.T) {
		packDir := writeProfileOverridePack(t, "view-only-scan-summary", map[string]string{
			"coordinator": "id: coordinator\ndescription: view-only scan.summary without generic recall\ncommand_effects: [read_only]\ntools:\n  skills_read: sticky\nrecall_views: [scan.summary]\n",
		})
		offered, results, scanID := runProductionCoordinatorScanScript(t, packDir, func(scanID string) []api.ToolCall {
			return []api.ToolCall{
				scanSummaryCall("call-summary", scanID),
				genericQueryCall,
				historyCall,
				scanFindingsCall("call-findings", scanID),
			}
		})
		meta, ok := findOfferedTool(offered, "recall")
		if !ok {
			t.Fatalf("expected record-only recall offered, got %v", wiring.SortedToolNamesFromMeta(offered))
		}
		assertRecordOnlySchemaAgreement(t, meta, []string{"scan.summary"})
		assertRecallRecordCompleted(t, results, "call-summary", "scan.summary", scanID)
		assertRecallRejectedWithCode(t, results, genericQueryCall.ID, "TOOL_ARGS_INVALID")
		assertRecallRejectedWithCode(t, results, historyCall.ID, "TOOL_ARGS_INVALID")
		assertRecallRejectedWithCode(t, results, "call-findings", "COORDINATOR_TOOL_DENIED")
		t.Logf("role=coordinator view-only denied codes: query=%v history=%v findings=%v",
			results[genericQueryCall.ID].Codes, results[historyCall.ID].Codes, results["call-findings"].Codes)
	})

	t.Run("record_only_last_view_removed_omits_recall", func(t *testing.T) {
		packDir := writeProfileOverridePack(t, "record-only-last-view-denied", map[string]string{
			"coordinator": "id: coordinator\ndescription: record-only profile with recall explicitly denied\ncommand_effects: [read_only]\ntools:\n  skills_read: sticky\nrecall_views: [scan.summary]\ndeny_tools:\n  - recall\n",
		})
		offered, results, _ := runProductionCoordinatorScanScript(t, packDir, func(scanID string) []api.ToolCall {
			return []api.ToolCall{scanSummaryCall("call-summary", scanID)}
		})
		if _, ok := findOfferedTool(offered, "recall"); ok {
			t.Fatalf("expected recall omitted when record-only recall is denied, got %v", wiring.SortedToolNamesFromMeta(offered))
		}
		assertRecallRejectedWithCode(t, results, "call-summary", "TOOL_NOT_OFFERED")
	})

	// Released legacy overlay migration controls through the real installed-pack
	// compatibility path: retired scan_summary / scan_query grants and denies
	// translate to recall record views while retired standalone names stay uncallable.
	t.Run("legacy_overlay_migration_controls", func(t *testing.T) {
		retiredScanSummaryCall := func(scanID string) api.ToolCall {
			return api.ToolCall{
				ID:   "call-retired-scan-summary",
				Name: "scan_summary",
				Args: map[string]any{"scan_ids": []any{scanID}},
			}
		}
		retiredScanQueryCall := func(scanID string) api.ToolCall {
			return api.ToolCall{
				ID:   "call-retired-scan-query",
				Name: "scan_query",
				Args: map[string]any{"scan_ids": []any{scanID}},
			}
		}

		t.Run("scan_summary_only_grant", func(t *testing.T) {
			packDir := writeProfileOverridePack(t, "legacy-scan-summary-only", map[string]string{
				"coordinator": "id: coordinator\ndescription: legacy scan_summary grant without recall\ncommand_effects: [read_only]\ntools:\n  skills_read: sticky\n  scan_summary: sticky\n",
			})
			offered, results, scanID := runProductionCoordinatorScanScript(t, packDir, func(scanID string) []api.ToolCall {
				return []api.ToolCall{
					scanSummaryCall("call-summary", scanID),
					genericQueryCall,
					historyCall,
					scanFindingsCall("call-findings", scanID),
					retiredScanSummaryCall(scanID),
				}
			})
			meta, ok := findOfferedTool(offered, "recall")
			if !ok {
				t.Fatalf("expected record-only recall offered, got %v", wiring.SortedToolNamesFromMeta(offered))
			}
			assertRecordOnlySchemaAgreement(t, meta, []string{"scan.summary"})
			assertRecallRecordCompleted(t, results, "call-summary", "scan.summary", scanID)
			assertRecallRejectedWithCode(t, results, genericQueryCall.ID, "TOOL_ARGS_INVALID")
			assertRecallRejectedWithCode(t, results, historyCall.ID, "TOOL_ARGS_INVALID")
			assertRecallRejectedWithCode(t, results, "call-findings", "COORDINATOR_TOOL_DENIED")
			assertRecallRejectedWithCode(t, results, "call-retired-scan-summary", "TOOL_NOT_OFFERED")
		})

		t.Run("scan_query_deny_preserves_sibling", func(t *testing.T) {
			packDir := writeProfileOverridePack(t, "legacy-scan-query-deny", map[string]string{
				"coordinator":      "id: coordinator\ndescription: legacy scan_query deny against stock scan views\ncommand_effects: [read_only]\ntools:\n  recall: sticky\n  skills_read: sticky\n  scan_list: sticky\n  scan_summary: sticky\n  scan_query: sticky\n  scan_compare: sticky\ndeny_tools:\n  - scan_query\n",
				"explore_readonly": "id: explore_readonly\ndescription: worker legacy scan_query deny\ncommand_effects: [read_only]\ntools:\n  recall: sticky\n  complete_leg: sticky\n  skills_read: sticky\n  scan_list: sticky\n  scan_summary: sticky\n  scan_query: sticky\n  scan_compare: sticky\ndeny_tools:\n  - scan_query\n",
			})
			for _, tc := range []struct {
				name       string
				run        func(*testing.T, *profileOverridePack, func(string) []api.ToolCall) ([]tools.ToolMeta, map[string]api.ToolResult, string)
				deniedCode string
			}{
				{"coordinator", runProductionCoordinatorScanScript, "COORDINATOR_TOOL_DENIED"},
				{"worker", runProductionWorkerScanScript, "TOOL_PROFILE_DENIED"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					offered, results, scanID := tc.run(t, packDir, func(scanID string) []api.ToolCall {
						return []api.ToolCall{
							scanSummaryCall("call-summary", scanID),
							scanFindingsCall("call-findings", scanID),
							retiredScanQueryCall(scanID),
						}
					})
					meta, ok := findOfferedTool(offered, "recall")
					if !ok {
						t.Fatalf("expected recall offered, got %v", wiring.SortedToolNamesFromMeta(offered))
					}
					assertFullRecallSchemaAgreement(t, meta)
					if slices.Contains(meta.RecallViews, "scan.findings") {
						t.Fatalf("denied scan.findings leaked into RecallViews: %v", meta.RecallViews)
					}
					if !slices.Contains(meta.RecallViews, "scan.summary") {
						t.Fatalf("expected scan.summary in RecallViews: %v", meta.RecallViews)
					}
					assertRecallRecordCompleted(t, results, "call-summary", "scan.summary", scanID)
					assertRecallRejectedWithCode(t, results, "call-findings", tc.deniedCode)
					assertRecallRejectedWithCode(t, results, "call-retired-scan-query", "TOOL_NOT_OFFERED")
				})
			}
		})

		t.Run("last_view_scan_summary_deny_omits_recall", func(t *testing.T) {
			packDir := writeProfileOverridePack(t, "legacy-last-view-deny", map[string]string{
				"coordinator":      "id: coordinator\ndescription: legacy scan_summary granted then denied\ncommand_effects: [read_only]\ntools:\n  skills_read: sticky\n  scan_summary: sticky\ndeny_tools:\n  - scan_summary\n",
				"explore_readonly": "id: explore_readonly\ndescription: worker legacy scan_summary granted then denied\ncommand_effects: [read_only]\ntools:\n  complete_leg: sticky\n  skills_read: sticky\n  scan_summary: sticky\ndeny_tools:\n  - scan_summary\n",
			})
			t.Run("worker_profile_access_omits_recall", func(t *testing.T) {
				offered, results, _ := runProductionWorkerScanScript(t, packDir, func(scanID string) []api.ToolCall {
					return []api.ToolCall{scanSummaryCall("call-summary", scanID), retiredScanSummaryCall(scanID)}
				})
				if _, ok := findOfferedTool(offered, "recall"); ok {
					t.Fatalf("expected recall omitted on profile-scoped worker when last legacy view is denied, got %v", wiring.SortedToolNamesFromMeta(offered))
				}
				assertRecallRejectedWithCode(t, results, "call-summary", "TOOL_NOT_OFFERED")
				assertRecallRejectedWithCode(t, results, "call-retired-scan-summary", "TOOL_NOT_OFFERED")
			})
			t.Run("coordinator_broadened_access_still_denies_view", func(t *testing.T) {
				offered, results, _ := runProductionCoordinatorScanScript(t, packDir, func(scanID string) []api.ToolCall {
					return []api.ToolCall{genericQueryCall, scanSummaryCall("call-summary", scanID), retiredScanSummaryCall(scanID)}
				})
				meta, ok := findOfferedTool(offered, "recall")
				if !ok {
					t.Fatalf("expected recall offered under broadened coordinator build access, got %v", wiring.SortedToolNamesFromMeta(offered))
				}
				assertFullRecallSchemaAgreement(t, meta)
				if slices.Contains(meta.RecallViews, "scan.summary") {
					t.Fatalf("denied scan.summary leaked into coordinator RecallViews: %v", meta.RecallViews)
				}
				assertRecallCompleted(t, results, genericQueryCall.ID)
				assertRecallRejectedWithCode(t, results, "call-summary", "COORDINATOR_TOOL_DENIED")
				assertRecallRejectedWithCode(t, results, "call-retired-scan-summary", "TOOL_NOT_OFFERED")
			})
		})

		t.Run("whole_successor_deny_overrides_legacy_grant", func(t *testing.T) {
			packDir := writeProfileOverridePack(t, "legacy-whole-successor-deny", map[string]string{
				"coordinator": "id: coordinator\ndescription: legacy scan_summary with whole-successor recall deny\ncommand_effects: [read_only]\ntools:\n  skills_read: sticky\n  scan_summary: sticky\ndeny_tools:\n  - recall\n",
			})
			offered, results, _ := runProductionCoordinatorScanScript(t, packDir, func(scanID string) []api.ToolCall {
				return []api.ToolCall{scanSummaryCall("call-summary", scanID), retiredScanSummaryCall(scanID)}
			})
			if _, ok := findOfferedTool(offered, "recall"); ok {
				t.Fatalf("expected recall omitted when whole successor recall is denied, got %v", wiring.SortedToolNamesFromMeta(offered))
			}
			assertRecallRejectedWithCode(t, results, "call-summary", "TOOL_NOT_OFFERED")
			assertRecallRejectedWithCode(t, results, "call-retired-scan-summary", "TOOL_NOT_OFFERED")
		})
	})
}
