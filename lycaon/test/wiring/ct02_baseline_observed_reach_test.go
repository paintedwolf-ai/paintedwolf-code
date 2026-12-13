package wiring

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

type ct02ObservedAction struct {
	Kind       string // "request_tools", "direct_call", "command_form"
	Target     string // tool name or command form
	CallName   string
	CallArgs   map[string]any
	WantLoaded *bool // optional expectation for request_tools
}

type ct02ObservedRow struct {
	CaseID          string
	ProfileID       string
	SurfaceID       string
	Mode            api.SessionMode
	Roots           int
	Kind            string
	Target          string
	Turn0Offered    bool
	PostLoadOffered bool
	Outcome         string
	RejectCode      string
}

func ct02HasTool(req modelcall.CompletionRequest, name string) bool {
	for _, m := range req.Tools {
		if m.Name == name {
			return true
		}
	}
	return false
}

func ct02ToolNames(req modelcall.CompletionRequest) []string {
	out := make([]string, 0, len(req.Tools))
	for _, m := range req.Tools {
		out = append(out, m.Name)
	}
	slices.Sort(out)
	return out
}

func ct02ExtractToolOutcome(reqs []modelcall.CompletionRequest, callID string) (outcome, rejectCode string) {
	for i := len(reqs) - 1; i >= 0; i-- {
		for _, m := range reqs[i].Messages {
			if m.Role != api.MessageRoleTool || m.ToolResult == nil || m.ToolResult.ToolCallID != callID {
				continue
			}
			outcome = string(m.ToolResult.Outcome)
			rejectCode = ct02ParseRejectCode(m.Content)
			return outcome, rejectCode
		}
	}
	return "no_result", ""
}

func ct02ParseRejectCode(content string) string {
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Code:") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "Code:"))
		}
	}
	return ""
}

func ct02RunObservedProbe(t *testing.T, spec ct02CaseSpec, action ct02ObservedAction) (ct02ObservedRow, []string) {
	t.Helper()
	ctx := t.Context()
	callID := "obs-" + action.Kind + "-" + action.Target
	cfg := &llm.MockConfig{
		Responses: []llm.MockResponseEntry{
			{
				Pattern:      "observed probe",
				ToolCalls:    []llm.MockToolCall{{ID: callID, Name: action.CallName, Args: action.CallArgs}},
				FollowUpText: "Observed probe complete.",
			},
		},
	}
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(cfg))
	opts := []Option{
		WithLLMClient(rec),
		WithDecider(&decidetest.Fake{}),
		WithoutCoordinatorLoop(),
	}
	if len(spec.InstalledPacks) > 0 {
		opts = append(opts, WithInstalledPack(spec.InstalledPacks...))
	}
	if spec.CustomSurface != "" {
		wfID := "ct02-obs-surface-" + spec.CustomSurface
		manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
			ID:      wfID,
			Version: "1.0.0",
			PhaseDefs: []workflowdef.PhaseDef{{
				ID:                 "probe",
				CoordinatorSurface: spec.CustomSurface,
				CompleteWhen:       "gates_satisfied",
			}},
		})
		opts = append(opts, WithManifestRegistry(map[string]workflowdef.Manifest{wfID + "@1.0.0": manifest}))
		spec.WorkflowID = wfID
		spec.WorkflowVersion = "1.0.0"
	}
	h := BuildForTest(t, opts...)
	h.Start(t)

	posture := spec.Posture
	if posture == "" {
		posture = api.SessionPostureBuild
	}
	mode := spec.Mode
	if mode == "" {
		mode = api.SessionModeAgent
	}
	createReq := api.CreateSessionRequest{Posture: posture, Mode: &mode}

	var sess *api.Session
	var err error
	var dir string
	rootCount := 1
	if spec.Rootless {
		rootCount = 0
		dir = t.TempDir()
		sess, err = h.CreateHarnessSession(t, createReq, dir)
		testutil.FailErr(t, "create session before detaching root", err)
		var rootID string
		testutil.FailErr(t, "find primary root", h.DB.QueryRowContext(ctx,
			"SELECT id FROM project_roots WHERE project_id = ? AND is_primary = 1", sess.ProjectID).Scan(&rootID))
		_, err = h.DB.ExecContext(ctx, "DELETE FROM project_roots WHERE id = ?", rootID)
		testutil.FailErr(t, "detach root", err)
	} else {
		dir = t.TempDir()
		WriteTestProjectApprovalsAllowWrite(t, dir)
		_ = WriteImplementFixture(t, dir)
		sess, err = h.CreateHarnessSession(t, createReq, dir)
		testutil.FailErr(t, "create session", err)
	}

	if spec.WorkflowID != "" {
		ownerCtx := h.OwnerCtx(t, ctx)
		_, err = h.Workflows.Manager.Starts.StartHuman(ownerCtx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID:      spec.WorkflowID,
			WorkflowVersion: spec.WorkflowVersion,
			Request:         "observed probe",
		})
		testutil.FailErr(t, "start workflow "+spec.WorkflowID, err)
	}

	targetSess := sess
	var workerJobID string
	if spec.WorkerAgent != "" {
		child, spawnErr := h.Sessions.Manager.Workers.SpawnChild(ctx, sess.ID, api.SpawnChildRequest{
			AgentType: spec.WorkerAgent,
			Prompt:    "observed probe",
		})
		testutil.FailErr(t, "spawn worker "+spec.WorkerAgent, spawnErr)
		targetSess = child
		workerJobID = "ct02-obs-job-" + spec.WorkerAgent
		_, err = h.DB.ExecContext(ctx,
			`INSERT INTO worker_jobs (id, project_id, workspace_path, parent_session_id, child_session_id, agent_type, prompt, brief, execution_target, status, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, 'observed probe', 'observed probe', 'local', 'running', ?)`,
			workerJobID, sess.ProjectID, dir, sess.ID, child.ID, spec.WorkerAgent, time.Now().UTC().Format(time.RFC3339),
		)
		testutil.FailErr(t, "insert worker_jobs row", err)
	}

	_ = ct02SeedLiveResource(t, h, targetSess, dir, spec.LiveResource)

	in := promptinput.Input{Text: "observed probe"}
	if spec.ToolProfile != "" {
		in.ToolProfile = spec.ToolProfile
	}
	if workerJobID != "" {
		in.WorkerJobID = workerJobID
		in.WorkerAssignment = true
	}
	_, err = h.Sessions.Manager.Submissions.Input(ctx, targetSess.ID, in)
	testutil.FailErr(t, "submit observed probe "+spec.ID+"/"+action.Kind+"/"+action.Target, err)

	reqs := conversationRequests(rec)
	if len(reqs) == 0 {
		t.Fatalf("%s/%s/%s: no conversation requests recorded", spec.ID, action.Kind, action.Target)
	}
	first := reqs[0]
	last := reqs[len(reqs)-1]
	outcome, rejectCode := ct02ExtractToolOutcome(reqs, callID)
	if outcome == "no_result" {
		if msgs, msgErr := h.Store.Transcript.GetMessages(ctx, targetSess.ID); msgErr == nil {
			for i := len(msgs) - 1; i >= 0; i-- {
				m := msgs[i]
				if m.Role != api.MessageRoleTool || m.ToolResult == nil {
					continue
				}
				if m.ToolResult.ToolCallID == callID {
					outcome = string(m.ToolResult.Outcome)
					rejectCode = ct02ParseRejectCode(m.Content)
					break
				}
			}
		}
	}
	if outcome == "no_result" {
		outcome = "missing_evidence"
	}

	profileID := first.Debug.ProfileID
	if profileID == "" {
		profileID = "coordinator"
	}
	return ct02ObservedRow{
		CaseID:          spec.ID,
		ProfileID:       profileID,
		SurfaceID:       first.Debug.Surface,
		Mode:            mode,
		Roots:           rootCount,
		Kind:            action.Kind,
		Target:          action.Target,
		Turn0Offered:    ct02HasTool(first, action.Target),
		PostLoadOffered: ct02HasTool(last, action.Target),
		Outcome:         outcome,
		RejectCode:      rejectCode,
	}, ct02ToolNames(first)
}

func TestCT02BaselineObservedReach(t *testing.T) {
	coordDenyPack := ct02WriteOverridePack(t, "fixture/ct02-obs-coord-deny", "painted-wolf/platform", "ct02_coord_deny.yaml", `id: ct02_coord_deny
description: CT02 observed explicit deny coordinator-like fixture
command_effects: [read_only, mutation, external_exec, network_egress]
tools:
  code_rewrite: true
  summarize: sticky
  recall: sticky
  read_findings: sticky
  read_review: sticky
  worker_history: sticky
  source_history: sticky
  scan_list: true
  scan_summary: true
  scan_query: true
  scan_compare: true
  wait: sticky
  command: sticky
  python: sticky
  command_output: true
  command_stop: true
  held_result: true
  held_stop: true
  terminal_open: sticky
  terminal_send: sticky
  terminal_read: sticky
  terminal_snapshot: sticky
  terminal_close: sticky
deny_tools:
  - command_output
  - terminal_read
  - scan_query
  - source_history
  - code_rewrite
  - edit
  - replace_lines
  - jq_edit
read_scope: coordinator_product_read
write_scope: coordinator_orchestration
wait_conditions: [next_worker_done, all_workers_idle, overlay_promote_pending, scan_done, process_done, watch_match, http_ready, port_ready]
`)

	workerDenyPack := ct02WriteOverridePack(t, "fixture/ct02-obs-worker-deny", "painted-wolf/platform", "ct02_worker_deny.yaml", `id: ct02_worker_deny
description: CT02 observed explicit deny worker fixture
command_effects: [read_only, mutation, external_exec, network_egress]
tools:
  code_rewrite: sticky
  summarize: sticky
  command: sticky
  python: sticky
  command_output: sticky
  command_stop: sticky
  recall: sticky
  read_findings: sticky
  read_review: sticky
  source_history: true
  scan_query: true
  scan_list: true
  scan_summary: true
  scan_compare: true
  wait: sticky
  held_result: true
  held_stop: true
  complete_leg: sticky
deny_tools:
  - command_output
  - read_findings
  - code_rewrite
  - edit
  - replace_lines
  - jq_edit
wait_conditions: [process_done, watch_match, http_ready, port_ready]
`)

	docsWriterPack := examplePackDir(t, "docs-writer")

	reqTools := func(target string) ct02ObservedAction {
		return ct02ObservedAction{
			Kind:     "request_tools",
			Target:   target,
			CallName: "request_tools",
			CallArgs: map[string]any{"need": target},
		}
	}
	directCall := func(target string, args map[string]any) ct02ObservedAction {
		if args == nil {
			args = map[string]any{}
		}
		return ct02ObservedAction{
			Kind:     "direct_call",
			Target:   target,
			CallName: target,
			CallArgs: args,
		}
	}
	cmdForm := func(form, cmd string) ct02ObservedAction {
		return ct02ObservedAction{
			Kind:     "command_form",
			Target:   "cmd:" + form,
			CallName: "command",
			CallArgs: map[string]any{"command": cmd},
		}
	}

	type probeGroup struct {
		spec    ct02CaseSpec
		actions []ct02ObservedAction
	}

	groups := []probeGroup{
		{
			spec: ct02CaseSpec{ID: "coord:implement_investigate", Posture: api.SessionPostureBuild},
			actions: []ct02ObservedAction{
				reqTools("command_output"),
				reqTools("terminal_read"),
				reqTools("scan_query"),
				reqTools("code_rewrite"),
				reqTools("worker_history"),
				reqTools("read_findings"),
				directCall("held_result", map[string]any{"handle": "missing"}),
				cmdForm("edit", "edit --help"),
				cmdForm("replace-lines", "replace-lines --help"),
				cmdForm("jq-edit", "jq-edit --help"),
				cmdForm("code-rewrite", "code-rewrite --help"),
			},
		},
		{
			spec: ct02CaseSpec{ID: "coord:observe_investigate", Posture: api.SessionPostureVet, CustomSurface: "observe_investigate"},
			actions: []ct02ObservedAction{
				reqTools("scan_query"),
				reqTools("code_rewrite"),
				reqTools("terminal_read"),
				cmdForm("edit", "edit --help"),
				cmdForm("code-rewrite", "code-rewrite --help"),
			},
		},
		{
			spec: ct02CaseSpec{ID: "ask:plain", Posture: api.SessionPostureBuild, Mode: api.SessionModeAsk},
			actions: []ct02ObservedAction{
				reqTools("scan_query"),
				reqTools("scan_pack"),
				reqTools("code_rewrite"),
				directCall("scan_pack", map[string]any{}),
				cmdForm("edit", "edit --help"),
			},
		},
		{
			spec: ct02CaseSpec{ID: "ask:workflow_recon", Posture: api.SessionPostureBuild, Mode: api.SessionModeAsk, WorkflowID: "recon-pack", WorkflowVersion: "1.0.1"},
			actions: []ct02ObservedAction{
				reqTools("worker_history"),
				reqTools("scan_pack"),
				reqTools("code_rewrite"),
				directCall("scan_pack", map[string]any{}),
				cmdForm("edit", "edit --help"),
			},
		},
		{
			spec: ct02CaseSpec{ID: "ask:workflow_observe_plan", Posture: api.SessionPostureBuild, Mode: api.SessionModeAsk, CustomSurface: "observe_plan"},
			actions: []ct02ObservedAction{
				reqTools("worker_history"),
				reqTools("scan_pack"),
				reqTools("code_rewrite"),
				directCall("scan_pack", map[string]any{}),
				cmdForm("edit", "edit --help"),
			},
		},
		{
			spec: ct02CaseSpec{ID: "rootless:investigate", Posture: api.SessionPostureBuild, Rootless: true},
			actions: []ct02ObservedAction{
				reqTools("scan_query"),
				reqTools("code_rewrite"),
				directCall("source_history", map[string]any{"path": "main.go"}),
				directCall("command", map[string]any{"command": "echo hi"}),
			},
		},
		{
			spec: ct02CaseSpec{ID: "editor:editor_file", Posture: api.SessionPostureBuild, ToolProfile: "editor_file"},
			actions: []ct02ObservedAction{
				reqTools("scan_summary"),
				directCall("terminal_read", map[string]any{"handle": "missing"}),
				cmdForm("edit", "edit --help"),
				cmdForm("replace-lines", "replace-lines --help"),
				cmdForm("jq-edit", "jq-edit --help"),
				cmdForm("code-rewrite", "code-rewrite --help"),
			},
		},
		{
			spec: ct02CaseSpec{ID: "worker:implement", Posture: api.SessionPostureBuild, WorkerAgent: orchestration.ProfileImplementer},
			actions: []ct02ObservedAction{
				reqTools("scan_query"),
				reqTools("source_history"),
				cmdForm("edit", "edit --help"),
				cmdForm("code-rewrite", "code-rewrite --help"),
			},
		},
		{
			spec: ct02CaseSpec{ID: "worker:explore_readonly", Posture: api.SessionPostureBuild, WorkerAgent: orchestration.ProfileRepoResearcher},
			actions: []ct02ObservedAction{
				reqTools("scan_query"),
				reqTools("source_history"),
				reqTools("code_rewrite"),
				cmdForm("edit", "edit --help"),
				cmdForm("code-rewrite", "code-rewrite --help"),
			},
		},
		{
			spec: ct02CaseSpec{ID: "override:coord_explicit_deny", Posture: api.SessionPostureBuild, ToolProfile: "ct02_coord_deny", LiveResource: "active_job_and_pty", InstalledPacks: []string{coordDenyPack}},
			actions: []ct02ObservedAction{
				reqTools("command_output"),
				reqTools("terminal_read"),
				reqTools("scan_query"),
				reqTools("code_rewrite"),
				directCall("command_output", map[string]any{"handle": "missing"}),
				directCall("code_rewrite", map[string]any{}),
				cmdForm("edit", "edit --help"),
				cmdForm("code-rewrite", "code-rewrite --help"),
			},
		},
		{
			spec: ct02CaseSpec{ID: "override:worker_explicit_deny", Posture: api.SessionPostureBuild, ToolProfile: "ct02_worker_deny", InstalledPacks: []string{workerDenyPack}},
			actions: []ct02ObservedAction{
				reqTools("scan_query"),
				reqTools("code_rewrite"),
				directCall("command_output", map[string]any{"handle": "missing"}),
				cmdForm("edit", "edit --help"),
				cmdForm("code-rewrite", "code-rewrite --help"),
			},
		},
		{
			spec: ct02CaseSpec{ID: "override:project_custom_docs", Posture: api.SessionPostureBuild, ToolProfile: "example_docs_only", InstalledPacks: []string{docsWriterPack}},
			actions: []ct02ObservedAction{
				reqTools("scan_query"),
				cmdForm("edit", "edit --help"),
				cmdForm("code-rewrite", "code-rewrite --help"),
			},
		},
	}

	var rows []ct02ObservedRow
	turn0Offers := map[string][]string{}
	for _, grp := range groups {
		for _, act := range grp.actions {
			var row ct02ObservedRow
			var offered []string
			t.Run(grp.spec.ID+"/"+act.Kind+"/"+act.Target, func(t *testing.T) {
				row, offered = ct02RunObservedProbe(t, grp.spec, act)
			})
			if row.CaseID != "" {
				rows = append(rows, row)
				if _, seen := turn0Offers[row.CaseID]; !seen {
					turn0Offers[row.CaseID] = offered
				}
			}
		}
	}

	// Compute effective Ask phase promotion directly from observed turn-0 req.Tools.
	askPlainSet := map[string]bool{}
	for _, name := range turn0Offers["ask:plain"] {
		askPlainSet[name] = true
	}
	promotedDiff := func(caseID string) []string {
		var diff []string
		for _, name := range turn0Offers[caseID] {
			if !askPlainSet[name] {
				diff = append(diff, name)
			}
		}
		return diff
	}
	reconPromoted := promotedDiff("ask:workflow_recon")
	observePlanPromoted := promotedDiff("ask:workflow_observe_plan")

	if testing.Verbose() {
		var sb strings.Builder
		sb.WriteString("\n=== CT02 EFFECTIVE ASK PHASE PROMOTION (OBSERVED TURN-0 REQ.TOOLS DELTA VS ASK:PLAIN) ===\n")
		sb.WriteString(fmt.Sprintf("ask:plain_tools (%d): %s\n", len(turn0Offers["ask:plain"]), strings.Join(turn0Offers["ask:plain"], ", ")))
		sb.WriteString(fmt.Sprintf("ask:workflow_recon_promoted (%d): %s\n", len(reconPromoted), strings.Join(reconPromoted, ", ")))
		sb.WriteString(fmt.Sprintf("ask:workflow_observe_plan_promoted (%d): %s\n", len(observePlanPromoted), strings.Join(observePlanPromoted, ", ")))
		sb.WriteString("\n=== CT02 BASELINE OBSERVED LOADER & DISPATCH REACH ===\n")
		sb.WriteString("case_id\tprofile\tsurface\tmode\troots\tkind\ttarget\tturn0_offered\tpost_load_offered\toutcome\treject_code\n")
		for _, r := range rows {
			sb.WriteString(fmt.Sprintf("%s\t%s\t%s\t%s\t%d\t%s\t%s\t%t\t%t\t%s\t%s\n",
				r.CaseID, r.ProfileID, r.SurfaceID, r.Mode, r.Roots, r.Kind, r.Target,
				r.Turn0Offered, r.PostLoadOffered, r.Outcome, r.RejectCode))
		}
		t.Log(sb.String())
	}

	// Assert effective Ask phase promotion actually promoted read-only workflow tools onto req.Tools.
	if len(reconPromoted) == 0 {
		t.Fatalf("ask:workflow_recon promoted no tools over ask:plain (plain=%v, recon=%v)", turn0Offers["ask:plain"], turn0Offers["ask:workflow_recon"])
	}
	if len(observePlanPromoted) == 0 {
		t.Fatalf("ask:workflow_observe_plan promoted no tools over ask:plain (plain=%v, observe_plan=%v)", turn0Offers["ask:plain"], turn0Offers["ask:workflow_observe_plan"])
	}
	for _, want := range []string{"scan_list", "scan_summary", "scan_query", "scan_compare", "fanout_plan", "workflow_advance"} {
		if !slices.Contains(reconPromoted, want) {
			t.Fatalf("ask:workflow_recon missing promoted tool %q (promoted=%v)", want, reconPromoted)
		}
		if !slices.Contains(observePlanPromoted, want) {
			t.Fatalf("ask:workflow_observe_plan missing promoted tool %q (promoted=%v)", want, observePlanPromoted)
		}
	}
	for _, askCase := range []string{"ask:plain", "ask:workflow_recon", "ask:workflow_observe_plan"} {
		if slices.Contains(turn0Offers[askCase], "scan_pack") {
			t.Fatalf("%s unexpectedly offered scan_pack in complete Ask offer: %v", askCase, turn0Offers[askCase])
		}
	}
	for _, r := range rows {
		if strings.HasPrefix(r.CaseID, "ask:") && r.Target == "scan_pack" {
			if r.Turn0Offered || r.PostLoadOffered {
				t.Fatalf("%s %s scan_pack unexpectedly offered (turn0=%v postLoad=%v outcome=%s code=%s)",
					r.CaseID, r.Kind, r.Turn0Offered, r.PostLoadOffered, r.Outcome, r.RejectCode)
			}
		}
	}
}
