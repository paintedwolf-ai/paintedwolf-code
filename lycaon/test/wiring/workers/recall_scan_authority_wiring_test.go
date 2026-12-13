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
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// recallAuthorityScriptMock drives a real coordinator or worker prompt loop,
// recording the exact offered tool schemas from production turn assembly and
// every tool result returned through the real executor and operation gate.
type recallAuthorityScriptMock struct {
	mu           sync.Mutex
	workerOnly   bool
	script       []api.ToolCall
	next         int
	offeredTools []tools.ToolMeta
	results      map[string]string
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
			m.results[msg.ToolResult.ToolCallID] = msg.ToolResult.Content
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

func findOfferedTool(metas []tools.ToolMeta, name string) (tools.ToolMeta, bool) {
	for _, m := range metas {
		if m.Name == name {
			return m, true
		}
	}
	return tools.ToolMeta{}, false
}

func assertRecallScanListSucceeded(t *testing.T, results map[string]string, callID string) {
	t.Helper()
	raw, ok := results[callID]
	if !ok {
		t.Fatalf("missing result for %s in %v", callID, results)
	}
	var payload struct {
		Record *struct {
			View string          `json:"view"`
			Data json.RawMessage `json:"data"`
		} `json:"record"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil || payload.Record == nil || payload.Record.View != "scan.list" {
		t.Fatalf("%s: expected successful scan.list record envelope, got %q (err=%v)", callID, raw, err)
	}
}

func assertRecallCallDenied(t *testing.T, results map[string]string, callID string) {
	t.Helper()
	raw, ok := results[callID]
	if !ok {
		t.Fatalf("missing result for %s in %v", callID, results)
	}
	var payload struct {
		Record *struct {
			View string `json:"view"`
		} `json:"record"`
		Hits []any `json:"hits"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err == nil && (payload.Record != nil || payload.Hits != nil) {
		t.Fatalf("%s: expected denial, got valid recall payload: %q", callID, raw)
	}
	if !strings.Contains(raw, "Rejected:") && !strings.Contains(raw, "Code:") && !strings.Contains(raw, ">>>") && !strings.Contains(strings.ToLower(raw), "denied") && !strings.Contains(strings.ToLower(raw), "not permitted") && !strings.Contains(strings.ToLower(raw), "not offered") {
		t.Fatalf("%s: expected rejection/denial message, got %q", callID, raw)
	}
}

func runProductionCoordinatorRecallScript(t *testing.T, packDir string, script ...api.ToolCall) ([]tools.ToolMeta, map[string]string) {
	t.Helper()
	mock := &recallAuthorityScriptMock{script: script, results: map[string]string{}}
	opts := []wiring.Option{wiring.WithLLMClient(mock)}
	if packDir != "" {
		opts = append(opts, wiring.WithInstalledPack(packDir))
	}
	h := wiring.BuildForTest(t, opts...)
	ctx := context.Background()
	dir := t.TempDir()
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create coordinator session", err)
	if _, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Check scan status."); err != nil {
		testutil.FailErr(t, "Submissions.Prompt", err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	return mock.offeredTools, mock.results
}

func runProductionWorkerRecallScript(t *testing.T, packDir string, script ...api.ToolCall) ([]tools.ToolMeta, map[string]string) {
	t.Helper()
	mock := &recallAuthorityScriptMock{workerOnly: true, script: script, results: map[string]string{}}
	opts := []wiring.Option{wiring.WithLLMClient(mock)}
	if packDir != "" {
		opts = append(opts, wiring.WithInstalledPack(packDir))
	}
	h := wiring.BuildForTest(t, opts...)
	ctx := context.Background()
	dir := t.TempDir()
	parent, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create parent session", err)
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
	return mock.offeredTools, mock.results
}

// TestProductionWorkflowAssemblyAndActualOperationGateRecallScanAuthority closes
// decision 198 end-to-end through real wiring.BuildForTest turn assembly, real
// Executor.Invoke policy evaluation, and the real app/boards/grounding.go
// operation gate (no custom gate, no manual turn construction).
func TestProductionWorkflowAssemblyAndActualOperationGateRecallScanAuthority(t *testing.T) {
	scanListCall := api.ToolCall{
		ID:   "call-scan-list",
		Name: "recall",
		Args: map[string]any{"record": map[string]any{"view": "scan.list"}},
	}
	scanFindingsCall := api.ToolCall{
		ID:   "call-scan-findings",
		Name: "recall",
		Args: map[string]any{"record": map[string]any{"view": "scan.findings", "params": map[string]any{"scan_ids": []any{"scan-1"}}}},
	}
	genericQueryCall := api.ToolCall{
		ID:   "call-generic-query",
		Name: "recall",
		Args: map[string]any{"query": "scan-1"},
	}
	historyCall := api.ToolCall{
		ID:   "call-history",
		Name: "recall",
		Args: map[string]any{"history": map[string]any{"search": "scan"}},
	}

	t.Run("partial_scan_exclusion_coordinator_and_worker", func(t *testing.T) {
		packDir := writeProfileOverridePack(t, "partial-scan-deny", map[string]string{
			"coordinator":      "id: coordinator\ndescription: coordinator without scan_query\ntools:\n  recall: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\ndeny_tools:\n  - scan_query\n",
			"explore_readonly": "id: explore_readonly\ndescription: worker without scan_query\ntools:\n  recall: sticky\n  complete_leg: sticky\nrecall_views: [scan.list, scan.summary, scan.findings, scan.compare]\ndeny_tools:\n  - scan_query\n",
		})
		for _, tc := range []struct {
			name string
			run  func(*testing.T, string, ...api.ToolCall) ([]tools.ToolMeta, map[string]string)
		}{
			{"coordinator", runProductionCoordinatorRecallScript},
			{"worker", runProductionWorkerRecallScript},
		} {
			t.Run(tc.name, func(t *testing.T) {
				offered, results := tc.run(t, packDir, scanListCall, scanFindingsCall)
				meta, ok := findOfferedTool(offered, "recall")
				if !ok {
					t.Fatalf("expected recall offered, got %+v", wiring.SortedToolNamesFromMeta(offered))
				}
				if slices.Contains(meta.RecallViews, "scan.findings") {
					t.Fatalf("denied scan.findings leaked into offered RecallViews: %v", meta.RecallViews)
				}
				if !slices.Contains(meta.RecallViews, "scan.list") {
					t.Fatalf("expected scan.list in offered RecallViews: %v", meta.RecallViews)
				}
				assertRecallScanListSucceeded(t, results, scanListCall.ID)
				assertRecallCallDenied(t, results, scanFindingsCall.ID)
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
			run  func(*testing.T, string, ...api.ToolCall) ([]tools.ToolMeta, map[string]string)
		}{
			{"coordinator", runProductionCoordinatorRecallScript},
			{"worker", runProductionWorkerRecallScript},
		} {
			t.Run(tc.name, func(t *testing.T) {
				offered, results := tc.run(t, packDir, scanListCall)
				if _, ok := findOfferedTool(offered, "recall"); ok {
					t.Fatalf("expected recall omitted when denied by profile/workflow, got %v", wiring.SortedToolNamesFromMeta(offered))
				}
				assertRecallCallDenied(t, results, scanListCall.ID)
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
				profileYAML: "id: coordinator\ndescription: legacy scan_list only\ntools:\n  scan_list: sticky\n",
			},
			{
				name:        "view_only_without_recall",
				profileYAML: "id: coordinator\ndescription: view-only scan.list\ntools: {}\nrecall_views: [scan.list]\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				packDir := writeProfileOverridePack(t, "legacy-"+tc.name, map[string]string{
					"coordinator": tc.profileYAML,
				})
				offered, results := runProductionCoordinatorRecallScript(t, packDir, scanListCall, genericQueryCall, historyCall, scanFindingsCall)
				meta, ok := findOfferedTool(offered, "recall")
				if !ok {
					t.Fatalf("expected record-only recall offered, got %v", wiring.SortedToolNamesFromMeta(offered))
				}
				if !slices.Equal(meta.RecallViews, []string{"scan.list"}) {
					t.Fatalf("RecallViews = %v, want [scan.list]", meta.RecallViews)
				}
				props, _ := meta.ArgsSchema["properties"].(map[string]any)
				for _, forbidden := range []string{"query", "history", "window", "widen", "limit"} {
					if _, exists := props[forbidden]; exists {
						t.Fatalf("record-only schema must omit %q, got %+v", forbidden, props)
					}
				}
				assertRecallScanListSucceeded(t, results, scanListCall.ID)
				assertRecallCallDenied(t, results, genericQueryCall.ID)
				assertRecallCallDenied(t, results, historyCall.ID)
				assertRecallCallDenied(t, results, scanFindingsCall.ID)
			})
		}
	})
}
