package wiring

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestCT02DisclosureAndRetirement(t *testing.T) {
	t.Run("retired_native_edit_forms_removed_from_catalog", runCT02RetiredFormsCatalog)
	t.Run("retired_code_rewrite_absent_and_refused", runCT02RetiredCodeRewriteRefused)
	t.Run("coordinator_disclosure_narrowed_without_handles", runCT02CoordinatorDisclosureNarrowed)
	t.Run("coordinator_resource_promotion_and_explicit_deny", runCT02CoordinatorResourcePromotion)
	t.Run("legacy_deny_tools_compatibility", runCT02LegacyDenyToolsCompat)
	t.Run("worker_isolation_preserved", runCT02WorkerIsolation)
}

func ct02OfferedNames(req modelcall.CompletionRequest) []string {
	out := make([]string, 0, len(req.Tools))
	for _, td := range req.Tools {
		out = append(out, td.Name)
	}
	slices.Sort(out)
	return out
}

func ct02ToolDefBytes(t *testing.T, req modelcall.CompletionRequest) int {
	t.Helper()
	raw, err := json.Marshal(req.Tools)
	testutil.FailErr(t, "marshal tool definitions", err)
	return len(raw)
}

func ct02WriteProfileOverridePack(t *testing.T, packID, profileFile, profileYAML string) string {
	t.Helper()
	dir := t.TempDir()
	extYAML := fmt.Sprintf(`manifest_version: 1
id: %s
name: CT02 Override Fixture
version: 1.0.0
compatibility:
  extension_api: "^1.0.0"
dependencies:
  painted-wolf/platform:
    version: "^1.0.0"
`, packID)
	testutil.FailErr(t, "write extension.yaml", os.WriteFile(filepath.Join(dir, "extension.yaml"), []byte(extYAML), 0o600))
	profDir := filepath.Join(dir, "tools", "profiles")
	testutil.FailErr(t, "mkdir tools/profiles", os.MkdirAll(profDir, 0o700))
	testutil.FailErr(t, "write profile yaml", os.WriteFile(filepath.Join(profDir, profileFile), []byte(profileYAML), 0o600))
	return dir
}

func ct02PromptAndWait(t *testing.T, h *Harness, sessionID, text string) {
	t.Helper()
	_, err := h.Sessions.Manager.Submissions.Prompt(t.Context(), sessionID, text)
	testutil.FailErr(t, "prompt "+text, err)
	WaitForSessionIdleGate(t, h, t.Context(), sessionID)
}

func runCT02RetiredFormsCatalog(t *testing.T) {
	cat, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load command-language-v1", err)
	retired := map[string]bool{
		"edit":          true,
		"replace-lines": true,
		"jq-edit":       true,
		"code-rewrite":  true,
	}
	for _, spec := range cat.Commands {
		if retired[spec.Name] {
			t.Fatalf("retired command form %q still present in command-language-v1", spec.Name)
		}
	}
	if _, ok := toolcontract.Lookup("code_rewrite"); ok {
		t.Fatal("retired tool code_rewrite still present in active toolcontract")
	}
	if _, ok := toolcontract.Retired("code_rewrite"); !ok {
		t.Fatal("code_rewrite missing from toolcontract retirements")
	}
}

func runCT02RetiredCodeRewriteRefused(t *testing.T) {
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{
			Pattern: "probe retired code_rewrite",
			ToolCalls: []llm.MockToolCall{
				{
					ID:   "ct02-req-retired",
					Name: "request_tools",
					Args: map[string]any{"need": "code_rewrite"},
				},
				{
					ID:   "ct02-call-retired",
					Name: "code_rewrite",
					Args: map[string]any{"path": "a.go", "pattern": "1", "rewrite": "2"},
				},
			},
			FollowUpText: "Retired tool probe complete.",
		}},
	}))
	h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
	h.Start(t)

	dir := t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, dir)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	ct02PromptAndWait(t, h, sess.ID, "probe retired code_rewrite")
	reqs := conversationRequests(rec)
	if len(reqs) == 0 {
		t.Fatal("expected at least one model request")
	}
	for i, req := range reqs {
		if slices.Contains(ct02OfferedNames(req), "code_rewrite") {
			t.Fatalf("request %d unexpectedly offered retired code_rewrite", i)
		}
	}

	msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "get transcript messages", err)
	assertRejectedCall := func(callID string) string {
		for i := len(reqs) - 1; i >= 0; i-- {
			for _, m := range reqs[i].Messages {
				if m.Role == wire.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == callID {
					if m.ToolResult.Outcome != wire.ToolResultOutcomeRejected {
						t.Fatalf("call %s outcome=%q, want rejected (body=%q)", callID, m.ToolResult.Outcome, m.Content)
					}
					return ct02ParseRejectCode(m.Content)
				}
			}
		}
		for _, m := range msgs {
			if m.Role == wire.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == callID {
				if m.ToolResult.Outcome != wire.ToolResultOutcomeRejected {
					t.Fatalf("call %s outcome=%q, want rejected (body=%q)", callID, m.ToolResult.Outcome, m.Content)
				}
				return ct02ParseRejectCode(m.Content)
			}
		}
		t.Fatalf("missing tool result for %s", callID)
		return ""
	}
	reqCode := assertRejectedCall("ct02-req-retired")
	callCode := assertRejectedCall("ct02-call-retired")
	if reqCode != "TOOL_REQUEST_UNMATCHED" {
		t.Fatalf("request_tools(code_rewrite) code=%q, want TOOL_REQUEST_UNMATCHED", reqCode)
	}
	t.Logf("retired_code_rewrite_absent_and_refused: request_code=%s direct_code=%s", reqCode, callCode)
}

func runCT02CoordinatorDisclosureNarrowed(t *testing.T) {
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{
			Pattern: "check narrowed disclosure",
			ToolCalls: []llm.MockToolCall{{
				ID:   "ct02-req-resource-only",
				Name: "request_tools",
				Args: map[string]any{"need": "command_output"},
			}},
			FollowUpText: "Narrowed disclosure checked.",
		}},
	}))
	h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
	h.Start(t)

	dir := t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, dir)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	ct02PromptAndWait(t, h, sess.ID, "check narrowed disclosure")
	reqs := conversationRequests(rec)
	if len(reqs) < 2 {
		t.Fatalf("expected 2 requests (initial + post-request_tools), got %d", len(reqs))
	}

	resourceExclusive := []string{
		"command_output", "command_stop",
		"terminal_send", "terminal_read", "terminal_snapshot", "terminal_close",
		"held_result", "held_stop",
		"code_rewrite",
	}
	for idx, req := range reqs {
		offered := ct02OfferedNames(req)
		for _, forbidden := range resourceExclusive {
			if slices.Contains(offered, forbidden) {
				t.Fatalf("request %d offered %q without active/retained handle (offered=%v)", idx, forbidden, offered)
			}
		}
	}
	firstOffered := ct02OfferedNames(reqs[0])
	if !slices.Contains(firstOffered, "command") {
		t.Fatalf("expected command launcher on coordinator floor, got %v", firstOffered)
	}
	if testing.Verbose() {
		t.Logf("post_removal_bytes surface=coordinator_build offered=%d system_bytes=%d tool_def_bytes=%d",
			len(reqs[0].Tools), len(reqs[0].SystemPrompt()), ct02ToolDefBytes(t, reqs[0]))
	}
}

func runCT02CoordinatorResourcePromotion(t *testing.T) {
	t.Run("promoted_after_background_job", func(t *testing.T) {
		rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
			Responses: []llm.MockResponseEntry{{
				Pattern: "start background job",
				ToolCalls: []llm.MockToolCall{{
					ID:   "ct02-bg-start",
					Name: "command",
					Args: map[string]any{"command": "sleep 0.1 &", "until_complete": false},
				}},
				FollowUpText: "Background job launched.",
			}},
		}))
		h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
		h.Start(t)

		dir := t.TempDir()
		WriteTestProjectApprovalsAllowWrite(t, dir)
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
		testutil.FailErr(t, "create session", err)

		ct02PromptAndWait(t, h, sess.ID, "start background job")
		reqs := conversationRequests(rec)
		if len(reqs) < 2 {
			t.Fatalf("expected 2 requests, got %d", len(reqs))
		}
		if slices.Contains(ct02OfferedNames(reqs[0]), "command_output") {
			t.Fatal("turn 0 offered command_output before any job existed")
		}
		turn1 := ct02OfferedNames(reqs[1])
		if !slices.Contains(turn1, "command_output") || !slices.Contains(turn1, "command_stop") {
			t.Fatalf("expected command_output/command_stop promoted after job, got %v", turn1)
		}
	})

	t.Run("explicit_deny_blocks_promotion", func(t *testing.T) {
		rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
			Responses: []llm.MockResponseEntry{{
				Pattern: "start background job denied",
				ToolCalls: []llm.MockToolCall{{
					ID:   "ct02-bg-start-deny",
					Name: "command",
					Args: map[string]any{"command": "sleep 0.1 &", "until_complete": false},
				}},
				FollowUpText: "Background job launched with explicit deny.",
			}},
		}))
		denyPack := ct02WriteProfileOverridePack(t, "fixture/ct02-deny-cmd-out", "ct02_deny_cmd_out.yaml", `id: ct02_deny_cmd_out
description: CT02 explicit deny command_output override
command_effects: [read_only, mutation, external_exec, network_egress]
tools:
  command: sticky
  command_output: sticky
  command_stop: sticky
  wait: sticky
deny_tools:
  - command_output
wait_conditions: [process_done, watch_match, http_ready, port_ready]
`)
		wfID := "ct02-deny-cmd-out-wf"
		manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
			ID:                 wfID,
			Version:            "1.0.0",
			CoordinatorProfile: "ct02_deny_cmd_out",
			PhaseDefs: []workflowdef.PhaseDef{{
				ID:                 "probe",
				CoordinatorSurface: "implement_investigate",
				CompleteWhen:       "gates_satisfied",
			}},
		})
		h := BuildForTest(t,
			WithLLMClient(rec),
			WithDecider(&decidetest.Fake{}),
			WithoutCoordinatorLoop(),
			WithInstalledPack(denyPack),
			WithManifestRegistry(map[string]workflowdef.Manifest{wfID + "@1.0.0": manifest}),
		)
		h.Start(t)

		dir := t.TempDir()
		WriteTestProjectApprovalsAllowWrite(t, dir)
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
		testutil.FailErr(t, "create session", err)
		_, err = h.Workflows.Manager.Starts.StartHuman(h.OwnerCtx(t, t.Context()), sess.ID, wire.StartWorkflowRunRequest{
			WorkflowID:      wfID,
			WorkflowVersion: "1.0.0",
			Request:         "ct02 deny probe",
		})
		testutil.FailErr(t, "start workflow "+wfID, err)
		ct02PromptAndWait(t, h, sess.ID, "start background job denied")

		reqs := conversationRequests(rec)
		if len(reqs) < 2 {
			t.Fatalf("expected >= 2 requests (initial + post-job), got %d", len(reqs))
		}
		jobOutcome, jobCode, jobBody := ct02FindToolResult(t, h, sess.ID, reqs, "ct02-bg-start-deny")
		if jobOutcome != string(wire.ToolResultOutcomeCompleted) {
			t.Fatalf("background job start failed: outcome=%q code=%q body=%q", jobOutcome, jobCode, jobBody)
		}
		turn1 := ct02OfferedNames(reqs[1])
		if !slices.Contains(turn1, "command_stop") {
			t.Fatalf("expected allowed sibling command_stop promoted after live job, got %v", turn1)
		}
		for i, req := range reqs {
			if slices.Contains(ct02OfferedNames(req), "command_output") {
				t.Fatalf("request %d promoted explicitly denied command_output", i)
			}
		}
	})
}

func ct02FindToolResult(t *testing.T, h *Harness, sessionID string, reqs []modelcall.CompletionRequest, callID string) (outcome, code, content string) {
	t.Helper()
	for i := len(reqs) - 1; i >= 0; i-- {
		for _, m := range reqs[i].Messages {
			if m.Role == wire.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == callID {
				return string(m.ToolResult.Outcome), ct02ParseRejectCode(m.Content), m.Content
			}
		}
	}
	msgs, err := h.Store.Transcript.GetMessages(t.Context(), sessionID)
	testutil.FailErr(t, "get transcript messages", err)
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == wire.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == callID {
			return string(m.ToolResult.Outcome), ct02ParseRejectCode(m.Content), m.Content
		}
	}
	return "missing_evidence", "", ""
}

func runCT02LegacyDenyToolsCompat(t *testing.T) {
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{
			Pattern: "check legacy deny_tools",
			ToolCalls: []llm.MockToolCall{{
				ID:   "ct02-legacy-write-probe",
				Name: "command",
				Args: map[string]any{"command": "printf 'blocked\\n' > legacy_denied.txt"},
			}},
			FollowUpText: "Legacy deny profile loaded.",
		}},
	}))
	legacyPack := ct02WriteProfileOverridePack(t, "fixture/ct02-legacy-deny", "ct02_legacy_deny.yaml", `id: ct02_legacy_deny
description: CT02 legacy deny_tools override
command_effects: [read_only, mutation, external_exec, network_egress]
tools:
  command: sticky
  wait: sticky
deny_tools:
  - recall
  - write
  - edit
  - replace_lines
  - code_rewrite
  - jq_edit
wait_conditions: [process_done, watch_match, http_ready, port_ready]
`)
	wfID := "ct02-legacy-deny-wf"
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:                 wfID,
		Version:            "1.0.0",
		CoordinatorProfile: "ct02_legacy_deny",
		PhaseDefs: []workflowdef.PhaseDef{{
			ID:                 "probe",
			CoordinatorSurface: "implement_investigate",
			CompleteWhen:       "gates_satisfied",
		}},
	})
	h := BuildForTest(t,
		WithLLMClient(rec),
		WithDecider(&decidetest.Fake{}),
		WithoutCoordinatorLoop(),
		WithInstalledPack(legacyPack),
		WithManifestRegistry(map[string]workflowdef.Manifest{wfID + "@1.0.0": manifest}),
	)
	h.Start(t)

	dir := t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, dir)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)
	_, err = h.Workflows.Manager.Starts.StartHuman(h.OwnerCtx(t, t.Context()), sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID:      wfID,
		WorkflowVersion: "1.0.0",
		Request:         "ct02 legacy deny probe",
	})
	testutil.FailErr(t, "start workflow "+wfID, err)
	ct02PromptAndWait(t, h, sess.ID, "check legacy deny_tools")

	reqs := conversationRequests(rec)
	if len(reqs) == 0 {
		t.Fatal("expected model request with legacy deny_tools overlay")
	}
	offered := ct02OfferedNames(reqs[0])
	// Prove override took effect via an active stock coordinator tool (recall)
	// in addition to legacy retired names.
	if slices.Contains(offered, "recall") {
		t.Fatalf("override pack did not take effect: stock tool recall still offered (%v)", offered)
	}
	for _, denied := range []string{"write", "edit", "replace_lines", "code_rewrite", "jq_edit"} {
		if slices.Contains(offered, denied) {
			t.Fatalf("legacy denied tool %q appeared in offer: %v", denied, offered)
		}
	}
	outcome, code, body := ct02FindToolResult(t, h, sess.ID, reqs, "ct02-legacy-write-probe")
	if outcome != string(wire.ToolResultOutcomeRejected) {
		t.Fatalf("expected denied write via command to be rejected, got outcome=%q code=%q body=%q", outcome, code, body)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "legacy_denied.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("denied write created legacy_denied.txt: %v", statErr)
	}
}

func runCT02WorkerIsolation(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load stock profiles", err)
	byID := map[string]sandbox.ToolProfile{}
	for _, p := range profiles {
		byID[p.ID] = p
	}
	for _, workerID := range []string{"explore_readonly", "implement", "worker_readonly"} {
		prof, ok := byID[workerID]
		if !ok {
			t.Fatalf("missing stock profile %q", workerID)
		}
		if _, hasCodeRewrite := prof.Tools["code_rewrite"]; hasCodeRewrite {
			t.Fatalf("worker profile %q still allows retired code_rewrite", workerID)
		}
		if _, hasTask := prof.Tools["task"]; hasTask {
			t.Fatalf("worker profile %q unexpectedly allows coordinator tool task", workerID)
		}
		if _, hasInstruct := prof.Tools["instruct_worker"]; hasInstruct {
			t.Fatalf("worker profile %q unexpectedly allows coordinator tool instruct_worker", workerID)
		}
	}
}
