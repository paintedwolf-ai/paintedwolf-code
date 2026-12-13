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

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type capturedToolOutcome struct {
	IsError bool
	Content string
	Code    string
}

type recallAuthorityScriptMock struct {
	mu           sync.Mutex
	workerOnly   bool
	script       []api.ToolCall
	next         int
	offeredTools []tools.ToolMeta
	outcomes     map[string]capturedToolOutcome
}

func parseRejectionCode(content string) string {
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if rest, ok := strings.CutPrefix(line, "Code:"); ok {
			return strings.TrimSpace(rest)
		}
		if rest, ok := strings.CutPrefix(line, "Rejected:"); ok {
			return strings.TrimSpace(rest)
		}
		if strings.HasPrefix(line, ">>>") {
			fields := strings.Fields(strings.TrimPrefix(line, ">>>"))
			if len(fields) > 0 {
				return strings.TrimRight(fields[0], ":")
			}
		}
	}
	return ""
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
	for _, msg := range req.Messages {
		if msg.Role == api.MessageRoleTool && msg.ToolResult != nil {
			m.outcomes[msg.ToolResult.ToolCallID] = capturedToolOutcome{
				IsError: msg.ToolResult.IsError,
				Content: msg.ToolResult.Content,
				Code:    parseRejectionCode(msg.ToolResult.Content),
			}
		}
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

func writeProfileOverridePack(t *testing.T, id string, profiles map[string]string) string {
	t.Helper()
	packDir := t.TempDir()
	manifest := "manifest_version: 1\nid: fixture/" + id + "\nname: " + id + "\nversion: 1.0.0\ncompatibility:\n  extension_api: \"^1.2.0\"\ndependencies:\n  painted-wolf/platform:\n    version: \"^1.2.0\"\n"
	testutil.FailErr(t, "write extension.yaml", os.WriteFile(filepath.Join(packDir, "extension.yaml"), []byte(manifest), 0o644))
	profDir := filepath.Join(packDir, "tools", "profiles")
	testutil.FailErr(t, "mkdir tools/profiles", os.MkdirAll(profDir, 0o755))
	for name, body := range profiles {
		testutil.FailErr(t, "write profile "+name, os.WriteFile(filepath.Join(profDir, name+".yaml"), []byte(body), 0o644))
	}
	return packDir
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

func assertRecallRecordSucceeded(t *testing.T, outcomes map[string]capturedToolOutcome, callID, wantView, wantContains string) {
	t.Helper()
	out, ok := outcomes[callID]
	if !ok {
		t.Fatalf("missing outcome for %s in %v", callID, outcomes)
	}
	if out.IsError {
		t.Fatalf("%s: unexpected error outcome (code=%q): %q", callID, out.Code, out.Content)
	}
	var payload struct {
		Record *struct {
			View string          `json:"view"`
			Data json.RawMessage `json:"data"`
		} `json:"record"`
	}
	if err := json.Unmarshal([]byte(out.Content), &payload); err != nil || payload.Record == nil || payload.Record.View != wantView {
		t.Fatalf("%s: expected successful %q record envelope, got %q (err=%v)", callID, wantView, out.Content, err)
	}
	if wantContains != "" && !strings.Contains(string(payload.Record.Data), wantContains) {
		t.Fatalf("%s: %q data missing %q: %s", callID, wantView, wantContains, string(payload.Record.Data))
	}
}

func assertRecallDeniedWithCode(t *testing.T, outcomes map[string]capturedToolOutcome, callID string, allowedCodes ...string) {
	t.Helper()
	out, ok := outcomes[callID]
	if !ok {
		t.Fatalf("missing outcome for %s in %v", callID, outcomes)
	}
	if !out.IsError {
		t.Fatalf("%s: expected error outcome, got non-error payload %q", callID, out.Content)
	}
	if out.Code == "" || !slices.Contains(allowedCodes, out.Code) {
		t.Fatalf("%s: denial code = %q, want one of %v (content=%q)", callID, out.Code, allowedCodes, out.Content)
	}
}

func runProductionCoordinatorScanScript(t *testing.T, packDir string, buildCalls func(scanID string) []api.ToolCall) ([]tools.ToolMeta, map[string]capturedToolOutcome, string) {
	t.Helper()
	mock := &recallAuthorityScriptMock{outcomes: map[string]capturedToolOutcome{}}
	opts := []wiring.Option{wiring.WithLLMClient(mock)}
	if packDir != "" {
		opts = append(opts, wiring.WithInstalledPack(packDir))
	}
	h := wiring.BuildForTest(t, opts...)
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
	defer mock.mu.Unlock()
	return mock.offeredTools, mock.outcomes, scanID
}

func runProductionWorkerScanScript(t *testing.T, packDir string, buildCalls func(scanID string) []api.ToolCall) ([]tools.ToolMeta, map[string]capturedToolOutcome, string) {
	t.Helper()
	mock := &recallAuthorityScriptMock{workerOnly: true, outcomes: map[string]capturedToolOutcome{}}
	opts := []wiring.Option{wiring.WithLLMClient(mock)}
	if packDir != "" {
		opts = append(opts, wiring.WithInstalledPack(packDir))
	}
	h := wiring.BuildForTest(t, opts...)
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
	_, err = h.Workers.Queue.Enqueue(ctx, task)
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := h.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
		ProjectID: parent.ProjectID, ExecutionTarget: api.ExecutionTargetLocal, ClaimedBy: "recall-scan-authority-test",
	})
	testutil.FailErr(t, "claim worker", err)
	_, err = wiring.WiringWorkerExecutor(h).Execute(ctx, *claimed, worker.RunContextForTask(*claimed, dir))
	testutil.FailErr(t, "worker Execute", err)
	mock.mu.Lock()
	defer mock.mu.Unlock()
	return mock.offeredTools, mock.outcomes, scanID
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
		Args: map[string]any{"history": map[string]any{"search": "rule-authz"}},
	}

	// Authorized baseline proves the seeded scan and finding are readable through
	// both scan.summary and scan.findings before applying denial controls.
	t.Run("authorized_baseline_valid_target", func(t *testing.T) {
		offered, outcomes, scanID := runProductionCoordinatorScanScript(t, "", func(scanID string) []api.ToolCall {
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
		if !slices.Contains(meta.RecallViews, "scan.summary") || !slices.Contains(meta.RecallViews, "scan.findings") {
			t.Fatalf("expected scan.summary and scan.findings in RecallViews, got %v", meta.RecallViews)
		}
		assertRecallRecordSucceeded(t, outcomes, "call-summary", "scan.summary", scanID)
		assertRecallRecordSucceeded(t, outcomes, "call-findings", "scan.findings", "rule-authz")
	})

	t.Run("partial_scan_exclusion_coordinator_and_worker", func(t *testing.T) {
		packDir := writeProfileOverridePack(t, "partial-scan-deny", map[string]string{
			"coordinator":      "id: coordinator\ndescription: coordinator without scan_query\ntools:\n  recall: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\ndeny_tools:\n  - scan_query\n",
			"explore_readonly": "id: explore_readonly\ndescription: worker without scan_query\ntools:\n  recall: sticky\n  complete_leg: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\ndeny_tools:\n  - scan_query\n",
		})
		for _, tc := range []struct {
			name string
			run  func(*testing.T, string, func(string) []api.ToolCall) ([]tools.ToolMeta, map[string]capturedToolOutcome, string)
		}{
			{"coordinator", runProductionCoordinatorScanScript},
			{"worker", runProductionWorkerScanScript},
		} {
			t.Run(tc.name, func(t *testing.T) {
				offered, outcomes, scanID := tc.run(t, packDir, func(scanID string) []api.ToolCall {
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
				assertRecallRecordSucceeded(t, outcomes, "call-summary", "scan.summary", scanID)
				assertRecallDeniedWithCode(t, outcomes, "call-findings", "TOOL_PROFILE_DENIED", "RECALL_SCOPE_NOT_PERMITTED")
			})
		}
	})

	t.Run("excluded_recall_and_scans_coordinator_and_worker", func(t *testing.T) {
		packDir := writeProfileOverridePack(t, "deny-all-recall-scans", map[string]string{
			"coordinator":      "id: coordinator\ndescription: coordinator without recall or scans\ntools:\n  ask_user: sticky\ndeny_tools:\n  - recall\n  - scan_list\n  - scan_summary\n  - scan_query\n  - scan_compare\n",
			"explore_readonly": "id: explore_readonly\ndescription: worker without recall or scans\ntools:\n  complete_leg: sticky\ndeny_tools:\n  - recall\n  - scan_list\n  - scan_summary\n  - scan_query\n  - scan_compare\n",
		})
		for _, tc := range []struct {
			name string
			run  func(*testing.T, string, func(string) []api.ToolCall) ([]tools.ToolMeta, map[string]capturedToolOutcome, string)
		}{
			{"coordinator", runProductionCoordinatorScanScript},
			{"worker", runProductionWorkerScanScript},
		} {
			t.Run(tc.name, func(t *testing.T) {
				offered, outcomes, _ := tc.run(t, packDir, func(scanID string) []api.ToolCall {
					return []api.ToolCall{scanSummaryCall("call-summary", scanID)}
				})
				if _, ok := findOfferedTool(offered, "recall"); ok {
					t.Fatalf("expected recall omitted when excluded, got %v", wiring.SortedToolNamesFromMeta(offered))
				}
				assertRecallDeniedWithCode(t, outcomes, "call-summary", "TOOL_NOT_OFFERED", "TOOL_PROFILE_DENIED")
			})
		}
	})

	t.Run("legacy_scan_only_without_generic_recall", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			profileYAML string
		}{
			{
				name:        "legacy_operation_grant",
				profileYAML: "id: coordinator\ndescription: legacy scan_summary only\ntools:\n  scan_summary: sticky\n",
			},
			{
				name:        "view_only_without_recall",
				profileYAML: "id: coordinator\ndescription: view-only scan.summary\ntools: {}\nrecall_views: [scan.summary]\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				packDir := writeProfileOverridePack(t, "legacy-"+tc.name, map[string]string{
					"coordinator": tc.profileYAML,
				})
				offered, outcomes, scanID := runProductionCoordinatorScanScript(t, packDir, func(scanID string) []api.ToolCall {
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
				assertRecallRecordSucceeded(t, outcomes, "call-summary", "scan.summary", scanID)
				assertRecallDeniedWithCode(t, outcomes, genericQueryCall.ID, "TOOL_PROFILE_DENIED", "RECALL_SCOPE_NOT_PERMITTED", "INVALID_TOOL_ARGS")
				assertRecallDeniedWithCode(t, outcomes, historyCall.ID, "TOOL_PROFILE_DENIED", "RECALL_SCOPE_NOT_PERMITTED", "INVALID_TOOL_ARGS")
				assertRecallDeniedWithCode(t, outcomes, "call-findings", "TOOL_PROFILE_DENIED", "RECALL_SCOPE_NOT_PERMITTED")
			})
		}
	})

	t.Run("record_only_last_view_removed_omits_recall", func(t *testing.T) {
		packDir := writeProfileOverridePack(t, "record-only-last-view-denied", map[string]string{
			"coordinator": "id: coordinator\ndescription: record-only profile with its last view denied\ntools: {}\nrecall_views: [scan.summary]\ndeny_tools:\n  - scan_summary\n",
		})
		offered, outcomes, _ := runProductionCoordinatorScanScript(t, packDir, func(scanID string) []api.ToolCall {
			return []api.ToolCall{scanSummaryCall("call-summary", scanID)}
		})
		if _, ok := findOfferedTool(offered, "recall"); ok {
			t.Fatalf("expected recall omitted when last record-only view is denied, got %v", wiring.SortedToolNamesFromMeta(offered))
		}
		assertRecallDeniedWithCode(t, outcomes, "call-summary", "TOOL_NOT_OFFERED", "TOOL_PROFILE_DENIED")
	})
}
