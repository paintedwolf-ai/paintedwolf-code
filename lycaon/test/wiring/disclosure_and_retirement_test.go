package wiring

import (
	"context"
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
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolvocab"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestDisclosureAndRetirement(t *testing.T) {
	t.Run("retired_name_is_not_offered_and_refused", runRetiredNameRefused)
	t.Run("coordinator_disclosure_narrowed_without_handles", runCoordinatorDisclosureNarrowed)
	t.Run("coordinator_resource_promotion_and_explicit_deny", runCoordinatorResourcePromotion)
	t.Run("surfaces_and_retained_resource_handles", runSurfacesAndHandles)
	t.Run("legacy_deny_tools_compatibility", runLegacyDenyToolsCompat)
	t.Run("worker_isolation_preserved", runWorkerIsolation)
}

func offeredToolNames(req modelcall.CompletionRequest) []string {
	out := make([]string, 0, len(req.Tools))
	for _, td := range req.Tools {
		out = append(out, td.Name)
	}
	slices.Sort(out)
	return out
}

func writeProfileOverridePack(t *testing.T, packID, profileFile, profileYAML string) string {
	t.Helper()
	dir := t.TempDir()
	extYAML := fmt.Sprintf(`manifest_version: 1
id: %s
name: Override Fixture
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

func promptAndWait(t *testing.T, h *Harness, sessionID, text string) {
	t.Helper()
	_, err := h.Sessions.Manager.Submissions.Prompt(t.Context(), sessionID, text)
	testutil.FailErr(t, "prompt "+text, err)
	WaitForSessionIdleGate(t, h, t.Context(), sessionID)
}

// A model can still name a retired tool it learned from an earlier session.
// Loading it and calling it are both refused, and no request offers it.
func runRetiredNameRefused(t *testing.T) {
	const retired = "code_rewrite"
	if _, ok := toolcontract.Retired(retired); !ok {
		t.Fatalf("%s is not in the retirement record", retired)
	}
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{
			Pattern: "use the retired tool",
			ToolCalls: []llm.MockToolCall{
				{ID: "load-retired", Name: "request_tools", Args: map[string]any{"need": retired}},
				{ID: "call-retired", Name: retired, Args: map[string]any{"path": "a.go", "pattern": "1", "rewrite": "2"}},
			},
			FollowUpText: "Done.",
		}},
	}))
	h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
	h.Start(t)
	dir := t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, dir)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	promptAndWait(t, h, sess.ID, "use the retired tool")
	reqs := conversationRequests(rec)
	if len(reqs) < 2 {
		t.Fatalf("expected >= 2 requests, got %d", len(reqs))
	}
	for i, req := range reqs {
		if slices.Contains(offeredToolNames(req), retired) {
			t.Fatalf("request %d offered retired %s", i, retired)
		}
	}
	for call, want := range map[string]string{"load-retired": "TOOL_REQUEST_UNMATCHED", "call-retired": "TOOL_NOT_OFFERED"} {
		outcome, code, body := findToolResult(t, h, sess.ID, reqs, call)
		if outcome != string(wire.ToolResultOutcomeRejected) || code != want {
			t.Fatalf("%s outcome=%q code=%q body=%q, want rejected/%s", call, outcome, code, body, want)
		}
	}
}

// offeredResourceControls returns the offered tools that act only on a live
// or retained resource.
func offeredResourceControls(req modelcall.CompletionRequest) []string {
	var out []string
	for _, name := range offeredToolNames(req) {
		if toolcontract.ResourceControl(name) {
			out = append(out, name)
		}
	}
	return out
}

func runCoordinatorDisclosureNarrowed(t *testing.T) {
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{
			Pattern: "check narrowed disclosure",
			ToolCalls: []llm.MockToolCall{{
				ID:   "req-resource-only",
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

	promptAndWait(t, h, sess.ID, "check narrowed disclosure")
	reqs := conversationRequests(rec)
	if len(reqs) < 2 {
		t.Fatalf("expected 2 requests (initial + post-request_tools), got %d", len(reqs))
	}

	for idx, req := range reqs {
		if controls := offeredResourceControls(req); len(controls) > 0 {
			t.Fatalf("request %d offered %v without a live or retained resource", idx, controls)
		}
	}
	firstOffered := offeredToolNames(reqs[0])
	if !slices.Contains(firstOffered, "command") {
		t.Fatalf("expected command launcher on coordinator floor, got %v", firstOffered)
	}
}

func runCoordinatorResourcePromotion(t *testing.T) {
	t.Run("promoted_after_background_job", func(t *testing.T) {
		rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
			Responses: []llm.MockResponseEntry{{
				Pattern: "start background job",
				ToolCalls: []llm.MockToolCall{{
					ID:   "bg-start",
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

		promptAndWait(t, h, sess.ID, "start background job")
		reqs := conversationRequests(rec)
		if len(reqs) < 2 {
			t.Fatalf("expected 2 requests, got %d", len(reqs))
		}
		if slices.Contains(offeredToolNames(reqs[0]), "command_output") {
			t.Fatal("turn 0 offered command_output before any job existed")
		}
		turn1 := offeredToolNames(reqs[1])
		if !slices.Contains(turn1, "command_output") || !slices.Contains(turn1, "command_stop") {
			t.Fatalf("expected command_output/command_stop promoted after job, got %v", turn1)
		}
	})

	t.Run("explicit_deny_blocks_promotion", func(t *testing.T) {
		rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
			Responses: []llm.MockResponseEntry{{
				Pattern: "start background job denied",
				ToolCalls: []llm.MockToolCall{{
					ID:   "bg-start-deny",
					Name: "command",
					Args: map[string]any{"command": "sleep 0.1 &", "until_complete": false},
				}},
				FollowUpText: "Background job launched with explicit deny.",
			}},
		}))
		denyPack := writeProfileOverridePack(t, "fixture/deny-cmd-out", "deny_cmd_out.yaml", `id: deny_cmd_out
description: explicit deny command_output override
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
		wfID := "deny-cmd-out-wf"
		manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
			ID:                 wfID,
			Version:            "1.0.0",
			CoordinatorProfile: "deny_cmd_out",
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
			Request:         "deny probe",
		})
		testutil.FailErr(t, "start workflow "+wfID, err)
		promptAndWait(t, h, sess.ID, "start background job denied")

		reqs := conversationRequests(rec)
		if len(reqs) < 2 {
			t.Fatalf("expected >= 2 requests (initial + post-job), got %d", len(reqs))
		}
		jobOutcome, jobCode, jobBody := findToolResult(t, h, sess.ID, reqs, "bg-start-deny")
		if jobOutcome != string(wire.ToolResultOutcomeCompleted) {
			t.Fatalf("background job start failed: outcome=%q code=%q body=%q", jobOutcome, jobCode, jobBody)
		}
		turn1 := offeredToolNames(reqs[1])
		if !slices.Contains(turn1, "command_stop") {
			t.Fatalf("expected allowed sibling command_stop promoted after live job, got %v", turn1)
		}
		for i, req := range reqs {
			if slices.Contains(offeredToolNames(req), "command_output") {
				t.Fatalf("request %d promoted explicitly denied command_output", i)
			}
		}
	})
}

func findToolResult(t *testing.T, h *Harness, sessionID string, reqs []modelcall.CompletionRequest, callID string) (outcome, code, content string) {
	t.Helper()
	for i := len(reqs) - 1; i >= 0; i-- {
		for _, m := range reqs[i].Messages {
			if m.Role == wire.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == callID {
				return string(m.ToolResult.Outcome), parseRejectCode(m.Content), m.Content
			}
		}
	}
	msgs, err := h.Store.Transcript.GetMessages(t.Context(), sessionID)
	testutil.FailErr(t, "get transcript messages", err)
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == wire.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == callID {
			return string(m.ToolResult.Outcome), parseRejectCode(m.Content), m.Content
		}
	}
	return "missing_evidence", "", ""
}

func runLegacyDenyToolsCompat(t *testing.T) {
	parseDenyYAML := func(t *testing.T, id, denyName string) sandbox.ToolProfile {
		t.Helper()
		raw := fmt.Sprintf(`id: %s
description: deny_tools loader probe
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

	// A profile that denies a retired tool still loads, and the retired name is
	// reported with the successors of the retirement record.
	for _, name := range []string{"code_rewrite", "edit", "jq_edit", "replace_lines"} {
		record, ok := toolcontract.Retired(name)
		if !ok {
			t.Fatalf("%s is not in the retirement record", name)
		}
		prof := parseDenyYAML(t, "retired_"+name, name)
		err := toolvocab.RetiredNames([]sandbox.ToolProfile{prof}, nil, nil)
		var retiredErr *toolcontract.RetiredToolError
		if !errors.As(err, &retiredErr) {
			t.Fatalf("RetiredNames(%q) = %v, want *toolcontract.RetiredToolError", name, err)
		}
		wantSite := fmt.Sprintf("profile %q deny", prof.ID)
		if retiredErr.Tool != name || retiredErr.Site != wantSite || !slices.Equal(retiredErr.Retirement.Successors, record.Successors) {
			t.Fatalf("RetiredToolError(%q) = %+v, want site %q and successors %v", name, retiredErr, wantSite, record.Successors)
		}
	}

	// A live command operation is not a retired name.
	writeProf := parseDenyYAML(t, "live_write", "write")
	if err := toolvocab.RetiredNames([]sandbox.ToolProfile{writeProf}, nil, nil); err != nil {
		t.Fatalf("RetiredNames(write) = %v, want nil for live command operation", err)
	}

	// Unpublished hyphenated native command forms are not registered retired tool names.
	for _, form := range []string{"replace-lines", "jq-edit", "code-rewrite"} {
		formProf := parseDenyYAML(t, "form_"+form, form)
		if err := toolvocab.RetiredNames([]sandbox.ToolProfile{formProf}, nil, nil); err != nil {
			t.Fatalf("RetiredNames(%q) = %v, want nil for unpublished command form", form, err)
		}
	}

	// Paired live control vs deny_tools: [recall, write] installed-pack override:
	// proves the override took effect (recall suppressed vs control) and attributes
	// the write rejection to deny_tools: [write] rather than generic shell failure.
	ctrlOffered, ctrlOutcome, ctrlCode, ctrlBody, ctrlDir := runWriteDenyProbe(
		t, "fixture/allow-write", "allow_write", "", "control_allowed.txt",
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

	denyOffered, denyOutcome, denyCode, denyBody, denyDir := runWriteDenyProbe(
		t, "fixture/deny-write", "deny_write", "deny_tools:\n  - recall\n  - write\n", "legacy_denied.txt",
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
}

func runWriteDenyProbe(t *testing.T, packID, profID, denyBlock, targetFile string) (offered []string, outcome, code, body, dir string) {
	t.Helper()
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{
			Pattern: "check write deny control",
			ToolCalls: []llm.MockToolCall{{
				ID:   "write-probe",
				Name: "command",
				Args: map[string]any{"command": "printf 'probe\\n' > " + targetFile},
			}},
			FollowUpText: "Write probe complete.",
		}},
	}))
	packYAML := fmt.Sprintf(`id: %s
description: write deny test profile
command_effects: [read_only, mutation, external_exec, network_egress]
tools:
  command: sticky
  recall: sticky
  wait: sticky
%swait_conditions: [process_done, watch_match, http_ready, port_ready]
`, profID, denyBlock)
	packDir := writeProfileOverridePack(t, packID, profID+".yaml", packYAML)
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
		Request:         "write probe",
	})
	testutil.FailErr(t, "start workflow "+wfID, err)
	h.SeedProgress(t, t.Context(), sess.ID)
	promptAndWait(t, h, sess.ID, "check write deny control")

	reqs := conversationRequests(rec)
	if len(reqs) == 0 {
		t.Fatal("expected model request")
	}
	outcome, code, body = findToolResult(t, h, sess.ID, reqs, "write-probe")
	return offeredToolNames(reqs[0]), outcome, code, body, dir
}

func runWorkerIsolation(t *testing.T) {
	var calls atomic.Int32
	scripted := llmtest.NewKickDrivenMock(llmtest.KickDrivenConfig{
		Fallback: func(_ context.Context, _ llmtest.Snapshot) modelcall.Completion {
			switch calls.Add(1) {
			case 1:
				return modelcall.Completion{
					ToolCalls: []wire.ToolCall{{
						ID:   "worker-coord-only",
						Name: "task",
						Args: map[string]any{"agent_type": "implementer", "prompt": "nested"},
					}},
				}
			case 2:
				return modelcall.Completion{
					ToolCalls: []wire.ToolCall{{
						ID:   "worker-allowed",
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
		"worker-iso-job", parent.ProjectID, dir, parent.ID, child.ID, "implementer", time.Now().UTC().Format(time.RFC3339),
	)
	testutil.FailErr(t, "insert worker_jobs row", err)

	_, err = h.Sessions.Manager.Submissions.Input(t.Context(), child.ID, promptinput.Input{
		TurnKind:         turnkind.User,
		Text:             "run worker isolation probe",
		WorkerJobID:      "worker-iso-job",
		WorkerAssignment: true,
	})
	testutil.FailErr(t, "submit worker isolation probe", err)
	reqs := conversationRequests(rec)
	if len(reqs) < 3 {
		t.Fatalf("expected >= 3 worker requests, got %d", len(reqs))
	}
	offered := offeredToolNames(reqs[0])
	if !slices.Contains(offered, "command") {
		t.Fatalf("worker offer missing positive control command: %v", offered)
	}
	for _, forbidden := range []string{"task", "instruct_worker"} {
		if slices.Contains(offered, forbidden) {
			t.Fatalf("worker offer unexpectedly exposed %q: %v", forbidden, offered)
		}
	}
	coordOutcome, coordCode, coordBody := findToolResult(t, h, child.ID, reqs, "worker-coord-only")
	if coordOutcome != string(wire.ToolResultOutcomeRejected) || coordCode != "TOOL_NOT_OFFERED" {
		t.Fatalf("worker forced task got outcome=%q code=%q body=%q, want rejected/TOOL_NOT_OFFERED", coordOutcome, coordCode, coordBody)
	}
	okOutcome, okCode, okBody := findToolResult(t, h, child.ID, reqs, "worker-allowed")
	if okOutcome != string(wire.ToolResultOutcomeCompleted) {
		t.Fatalf("worker allowed command got outcome=%q code=%q body=%q, want completed", okOutcome, okCode, okBody)
	}
}

func runSurfacesAndHandles(t *testing.T) {
	t.Run("coordinator_phases_and_ask_exclude_resource_controls", runPhasesAndAsk)
	t.Run("retained_job_and_pty_handles_promote_controls", runRetainedJobAndPTY)
	t.Run("restored_session_omits_stale_resource_controls", runRestoredSession)
	t.Run("deferred_request_tools_loads_active_not_resource_exclusive", runDeferredRequestTools)
}

func runPhasesAndAsk(t *testing.T) {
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
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
				Responses: []llm.MockResponseEntry{{Pattern: "surface probe", FollowUpText: "ok"}},
			}))
			opts := []Option{WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop()}
			wfID := ""
			if tc.surfaceID != "" {
				wfID = "probe-" + tc.surfaceID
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
					Request:         "surface probe",
				})
				testutil.FailErr(t, "start workflow", err)
			}
			promptAndWait(t, h, sess.ID, "surface probe")
			reqs := conversationRequests(rec)
			if len(reqs) == 0 {
				t.Fatal("expected model request")
			}
			offered := offeredToolNames(reqs[0])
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
			if controls := offeredResourceControls(reqs[0]); len(controls) > 0 {
				t.Fatalf("surface %s offered %v without a live or retained resource", tc.name, controls)
			}
		})
	}
}

func runRetainedJobAndPTY(t *testing.T) {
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
				Launch:     lycexec.HostLaunch("retained job"),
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

		promptAndWait(t, h, sess.ID, "check after job settles")
		reqs := conversationRequests(rec)
		if len(reqs) == 0 {
			t.Fatal("expected model request after retained job")
		}
		last := offeredToolNames(reqs[len(reqs)-1])
		if !slices.Contains(last, "command_output") || !slices.Contains(last, "command_stop") {
			t.Fatalf("retained job handle did not keep command_output/command_stop promoted: %v", last)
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
			Launch:     lycexec.HostLaunch("retained pty"),
			Stages:     []lycexec.Stage{portableFixtureStage(t)},
		}, hostcmd.NewRunner(), lycexec.WinSize{}, confine.SpawnFacts{})
		testutil.FailErr(t, "start pty", err)
		t.Cleanup(func() { _, _ = bg.Terminal.ClosePTY(sess.ID, handle) })
		testutil.WaitFor(t, "pty settles into retained handle", func() bool {
			return bg.CountLivePTYs(sess.ID) == 0 && bg.HasPTYHandles(sess.ID)
		})

		promptAndWait(t, h, sess.ID, "check after pty settles")
		reqs := conversationRequests(rec)
		if len(reqs) == 0 {
			t.Fatal("expected model request after retained PTY")
		}
		last := offeredToolNames(reqs[len(reqs)-1])
		for _, want := range []string{"terminal_send", "terminal_read", "terminal_snapshot", "terminal_close"} {
			if !slices.Contains(last, want) {
				t.Fatalf("retained PTY handle did not keep %q promoted (offered=%v)", want, last)
			}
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
			DisplayTitle: "retained held",
			ProjectID:    sess.ProjectID,
			SessionID:    sess.ID,
			ToolCallID:   "held-ret-1",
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

		promptAndWait(t, h, sess.ID, "check after held settles")
		reqs := conversationRequests(rec)
		if len(reqs) == 0 {
			t.Fatal("expected model request after retained held call")
		}
		last := offeredToolNames(reqs[len(reqs)-1])
		for _, want := range []string{"held_result", "held_stop"} {
			if !slices.Contains(last, want) {
				t.Fatalf("retained held handle did not keep %q promoted (offered=%v)", want, last)
			}
		}
	})
}

func runRestoredSession(t *testing.T) {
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
				Launch:     lycexec.HostLaunch("restart job"),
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
		promptAndWait(t, h1, sess.ID, "before restart")
		reqs1 := conversationRequests(rec1)
		if len(reqs1) == 0 {
			t.Fatal("expected request before restart")
		}
		beforeOffered := offeredToolNames(reqs1[len(reqs1)-1])
		if !slices.Contains(beforeOffered, "command_output") || !slices.Contains(beforeOffered, "command_stop") {
			t.Fatalf("expected retained handle to promote command_output/command_stop before restart: %v", beforeOffered)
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
	promptAndWait(t, h2, sessionID, "after restart")
	reqs2 := conversationRequests(rec2)
	if len(reqs2) == 0 {
		t.Fatal("expected request after restart")
	}
	afterOffered := offeredToolNames(reqs2[len(reqs2)-1])
	for _, want := range []string{"command", "terminal_open"} {
		if !slices.Contains(afterOffered, want) {
			t.Fatalf("restored session missing launcher %q: %v", want, afterOffered)
		}
	}
	if controls := offeredResourceControls(reqs2[len(reqs2)-1]); len(controls) > 0 {
		t.Fatalf("restored session offered %v for resources that ended with the previous run", controls)
	}
}

func runDeferredRequestTools(t *testing.T) {
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{
			Pattern: "load deferred scan_query",
			ToolCalls: []llm.MockToolCall{{
				ID:   "load-scan",
				Name: "request_tools",
				Args: map[string]any{"need": "scan_query"},
			}},
			FollowUpText: "loaded scan_query",
		}},
	}))
	h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
	h.Start(t)
	dir := t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, dir)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	promptAndWait(t, h, sess.ID, "load deferred scan_query")
	reqs := conversationRequests(rec)
	if len(reqs) < 2 {
		t.Fatalf("expected >= 2 requests, got %d", len(reqs))
	}
	if slices.Contains(offeredToolNames(reqs[0]), "scan_query") {
		t.Fatal("turn 0 offered deferred scan_query before request_tools")
	}
	if !slices.Contains(offeredToolNames(reqs[1]), "scan_query") {
		t.Fatalf("request_tools(scan_query) did not promote scan_query: %v", offeredToolNames(reqs[1]))
	}
}
