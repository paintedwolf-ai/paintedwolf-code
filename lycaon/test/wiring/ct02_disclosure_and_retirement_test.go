package wiring

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolvocab"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestCT02DisclosureAndRetirement(t *testing.T) {
	t.Run("retired_native_edit_forms_removed_from_catalog", runCT02RetiredFormsCatalog)
	t.Run("retired_code_rewrite_absent_and_refused", runCT02RetiredCodeRewriteRefused)
	t.Run("coordinator_disclosure_narrowed_without_handles", runCT02CoordinatorDisclosureNarrowed)
	t.Run("coordinator_resource_promotion_and_explicit_deny", runCT02CoordinatorResourcePromotion)
	t.Run("a3_surfaces_and_retained_resource_handles", runCT02A3SurfacesAndHandles)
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
	t.Run("request_tools_rejects_retired_code_rewrite", func(t *testing.T) {
		rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
			Responses: []llm.MockResponseEntry{{
				Pattern: "request retired code_rewrite",
				ToolCalls: []llm.MockToolCall{{
					ID:   "ct02-req-retired",
					Name: "request_tools",
					Args: map[string]any{"need": "code_rewrite"},
				}},
				FollowUpText: "Retired tool request complete.",
			}},
		}))
		h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
		h.Start(t)

		dir := t.TempDir()
		WriteTestProjectApprovalsAllowWrite(t, dir)
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
		testutil.FailErr(t, "create session", err)

		ct02PromptAndWait(t, h, sess.ID, "request retired code_rewrite")
		reqs := conversationRequests(rec)
		if len(reqs) < 2 {
			t.Fatalf("expected >= 2 requests, got %d", len(reqs))
		}
		for i, req := range reqs {
			if slices.Contains(ct02OfferedNames(req), "code_rewrite") {
				t.Fatalf("request %d unexpectedly offered retired code_rewrite", i)
			}
		}
		outcome, code, body := ct02FindToolResult(t, h, sess.ID, reqs, "ct02-req-retired")
		if outcome != string(wire.ToolResultOutcomeRejected) || code != "TOOL_REQUEST_UNMATCHED" {
			t.Fatalf("request_tools(code_rewrite) outcome=%q code=%q body=%q, want rejected/TOOL_REQUEST_UNMATCHED", outcome, code, body)
		}
	})

	t.Run("direct_call_rejects_retired_code_rewrite", func(t *testing.T) {
		var calls atomic.Int32
		scripted := llmtest.NewKickDrivenMock(llmtest.KickDrivenConfig{
			Fallback: func(_ context.Context, _ llmtest.Snapshot) modelcall.Completion {
				if calls.Add(1) == 1 {
					return modelcall.Completion{
						ToolCalls: []wire.ToolCall{{
							ID:   "ct02-call-retired",
							Name: "code_rewrite",
							Args: map[string]any{"path": "a.go", "pattern": "1", "rewrite": "2"},
						}},
					}
				}
				return modelcall.Completion{Content: "Retired tool direct call complete."}
			},
		})
		rec := llmtest.NewRecordingClient(scripted)
		h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
		h.Start(t)

		dir := t.TempDir()
		WriteTestProjectApprovalsAllowWrite(t, dir)
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
		testutil.FailErr(t, "create session", err)

		ct02PromptAndWait(t, h, sess.ID, "call retired code_rewrite")
		reqs := conversationRequests(rec)
		if len(reqs) < 2 {
			t.Fatalf("expected >= 2 requests, got %d", len(reqs))
		}
		for i, req := range reqs {
			if slices.Contains(ct02OfferedNames(req), "code_rewrite") {
				t.Fatalf("request %d unexpectedly offered retired code_rewrite", i)
			}
		}
		outcome, code, body := ct02FindToolResult(t, h, sess.ID, reqs, "ct02-call-retired")
		if outcome != string(wire.ToolResultOutcomeRejected) || code != "TOOL_NOT_OFFERED" {
			t.Fatalf("direct code_rewrite outcome=%q code=%q body=%q (reqs=%d), want rejected/TOOL_NOT_OFFERED", outcome, code, body, len(reqs))
		}
		t.Logf("direct_call_rejects_retired_code_rewrite: outcome=%s code=%s", outcome, code)
	})
}

func runCT02CoordinatorDisclosureNarrowed(t *testing.T) {
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{
			Pattern: "check narrowed disclosure",
			ToolCalls: []llm.MockToolCall{{
				ID:   "ct02-req-resource-only",
				Name: "request_tools",
				Args: map[string]any{"need": "command_stop"},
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
		if slices.Contains(ct02OfferedNames(reqs[0]), "command_stop") || slices.Contains(ct02OfferedNames(reqs[0]), "command_output") {
			t.Fatal("turn 0 offered command_stop or retired command_output before any job existed")
		}
		turn1 := ct02OfferedNames(reqs[1])
		if !slices.Contains(turn1, "command_stop") || slices.Contains(turn1, "command_output") {
			t.Fatalf("expected command_stop promoted (and retired command_output absent) after job, got %v", turn1)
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
	parseDenyYAML := func(t *testing.T, id, denyName string) sandbox.ToolProfile {
		t.Helper()
		raw := fmt.Sprintf(`id: %s
description: CT02 deny_tools loader probe
command_effects: [read_only, mutation]
tools:
  command: sticky
  wait: sticky
deny_tools:
  - %s
wait_conditions: [process_done, watch_match, http_ready, port_ready]
`, id, denyName)
		parsed, err := sandbox.ParseToolProfile([]byte(raw), nil)
		testutil.FailErr(t, "parse profile YAML for "+denyName, err)
		if !parsed.ToolDenied(denyName) || parsed.ToolAllowed(denyName) {
			t.Fatalf("parsed profile %s failed to deny %q", id, denyName)
		}
		if !parsed.ToolAllowed("command") || !parsed.ToolAllowed("wait") {
			t.Fatalf("parsed profile %s unexpectedly blocked command/wait", id)
		}
		return parsed
	}

	// 1. Historical underscore retired tool names: ParseToolProfile loads the YAML,
	// while toolvocab.RetiredNames returns typed *toolcontract.RetiredToolError with
	// exact Tool, Site, and Retirement.Successors (code_rewrite -> [command, python];
	// historical edit/jq_edit/replace_lines -> [command]).
	retiredExpectations := []struct {
		name       string
		successors []string
	}{
		{name: "code_rewrite", successors: []string{"command", "python"}},
		{name: "edit", successors: []string{"command"}},
		{name: "jq_edit", successors: []string{"command"}},
		{name: "replace_lines", successors: []string{"command"}},
	}
	for _, tc := range retiredExpectations {
		prof := parseDenyYAML(t, "ct02_retired_"+tc.name, tc.name)
		err := toolvocab.RetiredNames([]sandbox.ToolProfile{prof}, nil, nil)
		var retiredErr *toolcontract.RetiredToolError
		if !errors.As(err, &retiredErr) {
			t.Fatalf("RetiredNames(%q) = %v, want *toolcontract.RetiredToolError", tc.name, err)
		}
		wantSite := fmt.Sprintf("profile %q deny", prof.ID)
		if retiredErr.Tool != tc.name || retiredErr.Site != wantSite || !slices.Equal(retiredErr.Retirement.Successors, tc.successors) {
			t.Fatalf("RetiredToolError(%q) = {Tool:%q Site:%q Successors:%v}, want {Tool:%q Site:%q Successors:%v}",
				tc.name, retiredErr.Tool, retiredErr.Site, retiredErr.Retirement.Successors, tc.name, wantSite, tc.successors)
		}
	}

	// 2. Separate allowed control for live command operation "write".
	writeProf := parseDenyYAML(t, "ct02_live_write", "write")
	if err := toolvocab.RetiredNames([]sandbox.ToolProfile{writeProf}, nil, nil); err != nil {
		t.Fatalf("RetiredNames(write) = %v, want nil for live command operation", err)
	}

	// 3. Unpublished hyphenated native command forms are not registered retired tool names.
	for _, form := range []string{"replace-lines", "jq-edit", "code-rewrite"} {
		formProf := parseDenyYAML(t, "ct02_form_"+form, form)
		if err := toolvocab.RetiredNames([]sandbox.ToolProfile{formProf}, nil, nil); err != nil {
			t.Fatalf("RetiredNames(%q) = %v, want nil for unpublished command form", form, err)
		}
	}

	// 4. Paired live control vs deny_tools: [recall, write] installed-pack override:
	// proves the override took effect (recall suppressed vs control) and attributes
	// the write rejection to deny_tools: [write] rather than generic shell failure.
	ctrlOffered, ctrlOutcome, ctrlCode, ctrlBody, ctrlDir := ct02RunWriteDenyProbe(
		t, "fixture/ct02-allow-write", "ct02_allow_write", "", "control_allowed.txt",
	)
	if !slices.Contains(ctrlOffered, "recall") {
		t.Fatalf("control profile missing recall: %v", ctrlOffered)
	}
	if ctrlOutcome != string(wire.ToolResultOutcomeCompleted) {
		t.Fatalf("allowed write control failed: outcome=%q code=%q body=%q", ctrlOutcome, ctrlCode, ctrlBody)
	}
	if _, statErr := os.Stat(filepath.Join(ctrlDir, "control_allowed.txt")); statErr != nil {
		t.Fatalf("allowed write control did not create control_allowed.txt: %v", statErr)
	}

	denyOffered, denyOutcome, denyCode, denyBody, denyDir := ct02RunWriteDenyProbe(
		t, "fixture/ct02-deny-write", "ct02_deny_write", "deny_tools:\n  - recall\n  - write\n", "legacy_denied.txt",
	)
	if slices.Contains(denyOffered, "recall") {
		t.Fatalf("deny override did not take effect: recall still offered (%v)", denyOffered)
	}
	if denyOutcome != string(wire.ToolResultOutcomeRejected) || denyCode != "COMMAND_OPERATION_NOT_ALLOWED" {
		t.Fatalf("expected denied write rejection COMMAND_OPERATION_NOT_ALLOWED, got outcome=%q code=%q body=%q", denyOutcome, denyCode, denyBody)
	}
	if _, statErr := os.Stat(filepath.Join(denyDir, "legacy_denied.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("denied write created legacy_denied.txt: %v", statErr)
	}
	t.Logf("legacy_deny_tools_compatibility: control=%s denied=%s/%s", ctrlOutcome, denyOutcome, denyCode)
}

func ct02RunWriteDenyProbe(t *testing.T, packID, profID, denyBlock, targetFile string) (offered []string, outcome, code, body, dir string) {
	t.Helper()
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{
			Pattern: "check write deny control",
			ToolCalls: []llm.MockToolCall{{
				ID:   "ct02-write-probe",
				Name: "command",
				Args: map[string]any{"command": "printf 'probe\\n' > " + targetFile},
			}},
			FollowUpText: "Write probe complete.",
		}},
	}))
	packYAML := fmt.Sprintf(`id: %s
description: CT02 write deny test profile
command_effects: [read_only, mutation, external_exec, network_egress]
tools:
  command: sticky
  recall: sticky
  wait: sticky
%swait_conditions: [process_done, watch_match, http_ready, port_ready]
`, profID, denyBlock)
	packDir := ct02WriteProfileOverridePack(t, packID, profID+".yaml", packYAML)
	wfID := profID + "-wf"
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:                 wfID,
		Version:            "1.0.0",
		CoordinatorProfile: profID,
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
		WithInstalledPack(packDir),
		WithManifestRegistry(map[string]workflowdef.Manifest{wfID + "@1.0.0": manifest}),
	)
	h.Start(t)

	dir = t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, dir)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)
	_, err = h.Workflows.Manager.Starts.StartHuman(h.OwnerCtx(t, t.Context()), sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID:      wfID,
		WorkflowVersion: "1.0.0",
		Request:         "ct02 write probe",
	})
	testutil.FailErr(t, "start workflow "+wfID, err)
	h.SeedProgress(t, t.Context(), sess.ID)
	ct02PromptAndWait(t, h, sess.ID, "check write deny control")

	reqs := conversationRequests(rec)
	if len(reqs) == 0 {
		t.Fatal("expected model request")
	}
	outcome, code, body = ct02FindToolResult(t, h, sess.ID, reqs, "ct02-write-probe")
	return ct02OfferedNames(reqs[0]), outcome, code, body, dir
}

func runCT02WorkerIsolation(t *testing.T) {
	var calls atomic.Int32
	scripted := llmtest.NewKickDrivenMock(llmtest.KickDrivenConfig{
		Fallback: func(_ context.Context, _ llmtest.Snapshot) modelcall.Completion {
			switch calls.Add(1) {
			case 1:
				return modelcall.Completion{
					ToolCalls: []wire.ToolCall{{
						ID:   "ct02-worker-retired",
						Name: "code_rewrite",
						Args: map[string]any{"path": "a.go", "pattern": "1", "rewrite": "2"},
					}},
				}
			case 2:
				return modelcall.Completion{
					ToolCalls: []wire.ToolCall{{
						ID:   "ct02-worker-coord-only",
						Name: "task",
						Args: map[string]any{"agent_type": "implementer", "prompt": "nested"},
					}},
				}
			case 3:
				return modelcall.Completion{
					ToolCalls: []wire.ToolCall{{
						ID:   "ct02-worker-allowed",
						Name: "command",
						Args: map[string]any{"command": "printf 'worker-ok\\n'"},
					}},
				}
			default:
				return modelcall.Completion{Content: "Worker isolation probe complete."}
			}
		},
	})
	rec := llmtest.NewRecordingClient(scripted)
	h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
	h.Start(t)

	dir := t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, dir)
	parent, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create parent session", err)

	child, err := h.Sessions.Manager.Workers.SpawnChild(t.Context(), parent.ID, wire.SpawnChildRequest{
		AgentType: "implementer",
		Prompt:    "worker isolation probe",
	})
	testutil.FailErr(t, "spawn implementer worker", err)
	_, err = h.DB.ExecContext(t.Context(),
		`INSERT INTO worker_jobs (id, project_id, workspace_path, parent_session_id, child_session_id, agent_type, prompt, brief, execution_target, status, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, 'worker isolation probe', 'worker isolation probe', 'local', 'running', ?)`,
		"ct02-worker-iso-job", parent.ProjectID, dir, parent.ID, child.ID, "implementer", time.Now().UTC().Format(time.RFC3339),
	)
	testutil.FailErr(t, "insert worker_jobs row", err)

	_, err = h.Sessions.Manager.Submissions.Input(t.Context(), child.ID, promptinput.Input{
		Text:             "run worker isolation probe",
		WorkerJobID:      "ct02-worker-iso-job",
		WorkerAssignment: true,
	})
	testutil.FailErr(t, "submit worker isolation probe", err)
	reqs := conversationRequests(rec)
	if len(reqs) < 4 {
		t.Fatalf("expected >= 4 worker requests, got %d", len(reqs))
	}
	offered := ct02OfferedNames(reqs[0])
	if !slices.Contains(offered, "command") {
		t.Fatalf("worker offer missing positive control command: %v", offered)
	}
	for _, forbidden := range []string{"code_rewrite", "task", "instruct_worker"} {
		if slices.Contains(offered, forbidden) {
			t.Fatalf("worker offer unexpectedly exposed %q: %v", forbidden, offered)
		}
	}
	retOutcome, retCode, retBody := ct02FindToolResult(t, h, child.ID, reqs, "ct02-worker-retired")
	if retOutcome != string(wire.ToolResultOutcomeRejected) || retCode != "TOOL_NOT_OFFERED" {
		t.Fatalf("worker forced code_rewrite got outcome=%q code=%q body=%q, want rejected/TOOL_NOT_OFFERED", retOutcome, retCode, retBody)
	}
	coordOutcome, coordCode, coordBody := ct02FindToolResult(t, h, child.ID, reqs, "ct02-worker-coord-only")
	if coordOutcome != string(wire.ToolResultOutcomeRejected) || coordCode != "TOOL_NOT_OFFERED" {
		t.Fatalf("worker forced task got outcome=%q code=%q body=%q, want rejected/TOOL_NOT_OFFERED", coordOutcome, coordCode, coordBody)
	}
	okOutcome, okCode, okBody := ct02FindToolResult(t, h, child.ID, reqs, "ct02-worker-allowed")
	if okOutcome != string(wire.ToolResultOutcomeCompleted) {
		t.Fatalf("worker allowed command got outcome=%q code=%q body=%q, want completed", okOutcome, okCode, okBody)
	}
	t.Logf("worker_isolation: offered=%d retired=%s/%s coord_only=%s/%s allowed=%s",
		len(offered), retOutcome, retCode, coordOutcome, coordCode, okOutcome)
}

func runCT02A3SurfacesAndHandles(t *testing.T) {
	t.Run("coordinator_phases_and_ask_exclude_resource_controls", runCT02A3PhasesAndAsk)
	t.Run("retained_job_and_pty_handles_promote_controls", runCT02A3RetainedJobAndPTY)
	t.Run("restored_session_omits_stale_resource_controls", runCT02A3RestoredSession)
	t.Run("deferred_request_tools_loads_active_not_resource_exclusive", runCT02A3DeferredRequestTools)
}

func runCT02A3PhasesAndAsk(t *testing.T) {
	cases := []struct {
		name        string
		surfaceID   string
		mode        wire.SessionMode
		wantOffered []string
		wantAbsent  []string
	}{
		{
			name:        "implement_dispatch",
			surfaceID:   "implement_dispatch",
			mode:        wire.SessionModeAgent,
			wantOffered: []string{"command", "task", "promote_overlay", "reject_overlay"},
			wantAbsent:  []string{"pack_board"},
		},
		{
			name:        "implement_overlay_review",
			surfaceID:   "implement_overlay_review",
			mode:        wire.SessionModeAgent,
			wantOffered: []string{"command", "preview_overlay", "promote_overlay", "reject_overlay"},
			wantAbsent:  []string{"request_tools"},
		},
		{
			name:        "implement_park",
			surfaceID:   "implement_park",
			mode:        wire.SessionModeAgent,
			wantOffered: []string{"command", "pack_board", "wait"},
			wantAbsent:  []string{"promote_overlay", "request_tools"},
		},
		{
			name:        "ask_plain",
			surfaceID:   "",
			mode:        wire.SessionModeAsk,
			wantOffered: []string{"command", "skills_read"},
			wantAbsent:  []string{"task", "promote_overlay", "scan_pack"},
		},
	}
	forbidden := []string{
		"code_rewrite", "command_output", "command_stop",
		"terminal_send", "terminal_read", "terminal_snapshot", "terminal_close",
		"held_result", "held_stop",
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
				Responses: []llm.MockResponseEntry{{Pattern: "a3 surface probe", FollowUpText: "ok"}},
			}))
			opts := []Option{WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop()}
			wfID := ""
			if tc.surfaceID != "" {
				wfID = "ct02-a3-" + tc.surfaceID
				manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
					ID:      wfID,
					Version: "1.0.0",
					PhaseDefs: []workflowdef.PhaseDef{{
						ID:                 "probe",
						CoordinatorSurface: tc.surfaceID,
						CompleteWhen:       "gates_satisfied",
					}},
				})
				opts = append(opts, WithManifestRegistry(map[string]workflowdef.Manifest{wfID + "@1.0.0": manifest}))
			}
			h := BuildForTest(t, opts...)
			h.Start(t)
			dir := t.TempDir()
			WriteTestProjectApprovalsAllowWrite(t, dir)
			mode := tc.mode
			sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{
				Posture: wire.SessionPostureBuild,
				Mode:    &mode,
			}, dir)
			testutil.FailErr(t, "create session", err)
			if wfID != "" {
				_, err = h.Workflows.Manager.Starts.StartHuman(h.OwnerCtx(t, t.Context()), sess.ID, wire.StartWorkflowRunRequest{
					WorkflowID:      wfID,
					WorkflowVersion: "1.0.0",
					Request:         "a3 surface probe",
				})
				testutil.FailErr(t, "start workflow", err)
			}
			ct02PromptAndWait(t, h, sess.ID, "a3 surface probe")
			reqs := conversationRequests(rec)
			if len(reqs) == 0 {
				t.Fatal("expected model request")
			}
			offered := ct02OfferedNames(reqs[0])
			for _, want := range tc.wantOffered {
				if !slices.Contains(offered, want) {
					t.Fatalf("surface %s missing distinguishing positive tool %q (offered=%v)", tc.name, want, offered)
				}
			}
			for _, absent := range tc.wantAbsent {
				if slices.Contains(offered, absent) {
					t.Fatalf("surface %s unexpectedly offered %q (offered=%v)", tc.name, absent, offered)
				}
			}
			for _, f := range forbidden {
				if slices.Contains(offered, f) {
					t.Fatalf("surface %s unexpectedly offered %q without handle (%v)", tc.name, f, offered)
				}
			}
			if testing.Verbose() {
				t.Logf("post_removal_bytes surface=%s offered=%d system_bytes=%d tool_def_bytes=%d",
					tc.name, len(reqs[0].Tools), len(reqs[0].SystemPrompt()), ct02ToolDefBytes(t, reqs[0]))
			}
		})
	}
}

func runCT02A3RetainedJobAndPTY(t *testing.T) {
	portableFixtureStage := func(t *testing.T) lycexec.Stage {
		t.Helper()
		binary, err := os.Executable()
		testutil.FailErr(t, "locate portable test fixture binary", err)
		return lycexec.Stage{Name: binary, Args: []string{"-test.run=^$"}}
	}

	t.Run("retained_job_keeps_command_output_promoted", func(t *testing.T) {
		rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
			Responses: []llm.MockResponseEntry{{Pattern: "check after job settles", FollowUpText: "settled check done"}},
		}))
		h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
		h.Start(t)
		dir := t.TempDir()
		WriteTestProjectApprovalsAllowWrite(t, dir)
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
		testutil.FailErr(t, "create session", err)

		bg := h.Sessions.Manager.Processes.Background
		handle, err := bg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
			SessionID: sess.ID,
			ProjectID: sess.ProjectID,
			Request: hostcmd.Request{
				ProjectDir: dir,
				Launch:     lycexec.HostLaunch("ct02 retained job"),
				Stages:     []lycexec.Stage{portableFixtureStage(t)},
			},
			Runner: hostcmd.NewRunner(),
			Mode:   bgprocess.JobModeBackground,
		})
		testutil.FailErr(t, "start background job", err)
		t.Cleanup(func() { _, _ = bg.Lifecycle.Stop(sess.ID, handle, bgprocess.TerminationAppQuit) })
		testutil.WaitFor(t, "job settles into retained handle", func() bool {
			known, running := bg.State(sess.ID, handle)
			return known && !running && len(bg.ActiveJobs(sess.ID)) == 0 && bg.HasPipelineHandles(sess.ID)
		})

		ct02PromptAndWait(t, h, sess.ID, "check after job settles")
		reqs := conversationRequests(rec)
		if len(reqs) == 0 {
			t.Fatal("expected model request after retained job")
		}
		last := ct02OfferedNames(reqs[len(reqs)-1])
		if !slices.Contains(last, "command_stop") || slices.Contains(last, "command_output") {
			t.Fatalf("retained job handle must keep command_stop promoted and retired command_output absent: %v", last)
		}
	})

	t.Run("retained_pty_keeps_terminal_controls_promoted", func(t *testing.T) {
		rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
			Responses: []llm.MockResponseEntry{{Pattern: "check after pty settles", FollowUpText: "pty settled"}},
		}))
		h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
		h.Start(t)
		dir := t.TempDir()
		WriteTestProjectApprovalsAllowWrite(t, dir)
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
		testutil.FailErr(t, "create session", err)

		bg := h.Sessions.Manager.Processes.Background
		handle, err := bg.Terminal.StartPTY(t.Context(), sess.ID, sess.ID, sess.ProjectID, hostcmd.Request{
			ProjectDir: dir,
			Launch:     lycexec.HostLaunch("ct02 retained pty"),
			Stages:     []lycexec.Stage{portableFixtureStage(t)},
		}, hostcmd.NewRunner(), lycexec.WinSize{}, confine.SpawnFacts{})
		testutil.FailErr(t, "start pty", err)
		t.Cleanup(func() { _, _ = bg.Terminal.ClosePTY(sess.ID, handle) })
		testutil.WaitFor(t, "pty settles into retained handle", func() bool {
			return bg.CountLivePTYs(sess.ID) == 0 && bg.HasPTYHandles(sess.ID)
		})

		ct02PromptAndWait(t, h, sess.ID, "check after pty settles")
		reqs := conversationRequests(rec)
		if len(reqs) == 0 {
			t.Fatal("expected model request after retained PTY")
		}
		last := ct02OfferedNames(reqs[len(reqs)-1])
		for _, want := range []string{"terminal_send", "terminal_snapshot", "terminal_close"} {
			if !slices.Contains(last, want) {
				t.Fatalf("retained PTY handle did not keep %q promoted (offered=%v)", want, last)
			}
		}
		if slices.Contains(last, "terminal_read") {
			t.Fatalf("retired terminal_read unexpectedly offered on retained PTY (offered=%v)", last)
		}
	})

	t.Run("retained_held_call_keeps_held_controls_promoted", func(t *testing.T) {
		rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
			Responses: []llm.MockResponseEntry{{Pattern: "check after held settles", FollowUpText: "held settled"}},
		}))
		h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
		h.Start(t)
		dir := t.TempDir()
		WriteTestProjectApprovalsAllowWrite(t, dir)
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
		testutil.FailErr(t, "create session", err)

		held := h.Sessions.Manager.Processes.Held
		release := make(chan struct{})
		out, err := held.Run(t.Context(), heldcall.Spec{
			DisplayTitle: "ct02 retained held",
			ProjectID:    sess.ProjectID,
			SessionID:    sess.ID,
			ToolCallID:   "ct02-held-ret-1",
			Tool:         "command",
			Budget:       5 * time.Millisecond,
		}, func(runCtx context.Context) heldcall.Settled {
			select {
			case <-release:
			case <-runCtx.Done():
			}
			return heldcall.Settled{Tool: "command", Content: "done", Outcome: wire.ToolResultOutcomeCompleted}
		})
		testutil.FailErr(t, "held.Run", err)
		close(release)
		testutil.WaitFor(t, "held call settles into retained handle", func() bool {
			st, stErr := held.Status(sess.ID, out.Handle)
			return stErr == nil && st.Known && !st.Running && st.Settled != nil && held.HasHandles(sess.ID)
		})

		ct02PromptAndWait(t, h, sess.ID, "check after held settles")
		reqs := conversationRequests(rec)
		if len(reqs) == 0 {
			t.Fatal("expected model request after retained held call")
		}
		last := ct02OfferedNames(reqs[len(reqs)-1])
		for _, want := range []string{"recall", "held_stop"} {
			if !slices.Contains(last, want) {
				t.Fatalf("retained held handle did not keep %q promoted (offered=%v)", want, last)
			}
		}
		if slices.Contains(last, "held_result") {
			t.Fatalf("retired held_result must not be offered (offered=%v)", last)
		}
	})
}

func runCT02A3RestoredSession(t *testing.T) {
	storeDir := t.TempDir()
	projectDir := t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, projectDir)
	binary, err := os.Executable()
	testutil.FailErr(t, "locate portable test fixture binary", err)

	var sessionID string
	t.Run("first_boot_promotes_retained_handle", func(t *testing.T) {
		rec1 := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
			Responses: []llm.MockResponseEntry{{Pattern: "before restart", FollowUpText: "before restart ok"}},
		}))
		h1 := BuildForTestAt(t, storeDir, WithLLMClient(rec1), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
		h1.Start(t)
		sess, createErr := h1.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, projectDir)
		testutil.FailErr(t, "create session", createErr)
		sessionID = sess.ID

		bg := h1.Sessions.Manager.Processes.Background
		handle, startErr := bg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
			SessionID: sess.ID,
			ProjectID: sess.ProjectID,
			Request: hostcmd.Request{
				ProjectDir: projectDir,
				Launch:     lycexec.HostLaunch("ct02 restart job"),
				Stages:     []lycexec.Stage{{Name: binary, Args: []string{"-test.run=^$"}}},
			},
			Runner: hostcmd.NewRunner(),
			Mode:   bgprocess.JobModeBackground,
		})
		testutil.FailErr(t, "start job before restart", startErr)
		testutil.WaitFor(t, "job settles into retained handle", func() bool {
			known, running := bg.State(sess.ID, handle)
			return known && !running && len(bg.ActiveJobs(sess.ID)) == 0 && bg.HasPipelineHandles(sess.ID)
		})
		ct02PromptAndWait(t, h1, sess.ID, "before restart")
		reqs1 := conversationRequests(rec1)
		if len(reqs1) == 0 {
			t.Fatal("expected request before restart")
		}
		beforeOffered := ct02OfferedNames(reqs1[len(reqs1)-1])
		if !slices.Contains(beforeOffered, "command_stop") || slices.Contains(beforeOffered, "command_output") {
			t.Fatalf("expected retained handle to promote command_stop (and omit retired command_output) before restart: %v", beforeOffered)
		}
	})

	rec2 := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{Pattern: "after restart", FollowUpText: "after restart ok"}},
	}))
	h2 := BuildForTestAt(t, storeDir, WithLLMClient(rec2), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
	h2.Start(t)
	reopened, err := h2.Store.Sessions.Get(t.Context(), sessionID)
	testutil.FailErr(t, "reopen persisted session", err)
	if reopened.ID != sessionID {
		t.Fatalf("reopened session %q, want %q", reopened.ID, sessionID)
	}
	ct02PromptAndWait(t, h2, sessionID, "after restart")
	reqs2 := conversationRequests(rec2)
	if len(reqs2) == 0 {
		t.Fatal("expected request after restart")
	}
	afterOffered := ct02OfferedNames(reqs2[len(reqs2)-1])
	for _, want := range []string{"command", "terminal_open"} {
		if !slices.Contains(afterOffered, want) {
			t.Fatalf("restored session missing launcher %q: %v", want, afterOffered)
		}
	}
	for _, stale := range []string{
		"command_output", "command_stop",
		"terminal_send", "terminal_read", "terminal_snapshot", "terminal_close",
		"held_result", "held_stop",
	} {
		if slices.Contains(afterOffered, stale) {
			t.Fatalf("restored session unexpectedly offered stale handle-gated tool %q: %v", stale, afterOffered)
		}
	}
	t.Logf("restored_session: session=%s offered=%d launchers_ok=true stale_controls_absent=true", sessionID, len(afterOffered))
}

func runCT02A3DeferredRequestTools(t *testing.T) {
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{
			Pattern: "load deferred scan_pack",
			ToolCalls: []llm.MockToolCall{{
				ID:   "ct02-load-scan",
				Name: "request_tools",
				Args: map[string]any{"need": "scan_pack"},
			}},
			FollowUpText: "loaded scan_pack",
		}},
	}))
	h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
	h.Start(t)
	dir := t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, dir)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	ct02PromptAndWait(t, h, sess.ID, "load deferred scan_pack")
	reqs := conversationRequests(rec)
	if len(reqs) < 2 {
		t.Fatalf("expected >= 2 requests, got %d", len(reqs))
	}
	if slices.Contains(ct02OfferedNames(reqs[0]), "scan_pack") {
		t.Fatal("turn 0 offered deferred scan_pack before request_tools")
	}
	if !slices.Contains(ct02OfferedNames(reqs[1]), "scan_pack") {
		t.Fatalf("request_tools(scan_pack) did not promote scan_pack: %v", ct02OfferedNames(reqs[1]))
	}
	for i, req := range reqs {
		if slices.Contains(ct02OfferedNames(req), "scan_query") {
			t.Fatalf("turn %d offered retired scan_query: %v", i, ct02OfferedNames(req))
		}
	}
}
