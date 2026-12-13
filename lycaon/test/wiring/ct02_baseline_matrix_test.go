package wiring

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolscope"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

var ct02TrackedTools = []string{
	// CT06
	"command_output",
	"terminal_read",
	"terminal_snapshot",
	"wait",
	// CT09
	"held_result",
	"held_stop",
	"recall",
	"source_history",
	"worker_history",
	"read_findings",
	"read_review",
	// CT10
	"scan_list",
	"scan_summary",
	"scan_query",
	"scan_compare",
	"scan_pack",
	// CT02 edit family
	"code_rewrite",
}

var ct02TrackedCommandForms = []string{
	"edit",
	"replace-lines",
	"jq-edit",
	"code-rewrite",
}

type ct02WireToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type ct02BaselineRow struct {
	CaseID            string
	ProfileID         string
	SurfaceID         string
	Mode              api.SessionMode
	Posture           api.SessionPosture
	RootCount         int
	ToolCount         int
	DeferredCount     int
	SystemPromptBytes int
	HostInjectBytes   int
	ToolDefsBytes     int
	ToolReach         map[string]string
	FormReach         map[string]string
	PerToolBytes      map[string]int
}

type ct02CaseSpec struct {
	ID              string
	Posture         api.SessionPosture
	Mode            api.SessionMode
	WorkflowID      string
	WorkflowVersion string
	CustomSurface   string
	WorkerAgent     string
	ToolProfile     string
	Rootless        bool
	LiveResource    string
	InstalledPacks  []string
	DeciderAbsent   bool
}

func ct02MockResponses() []llm.MockResponseEntry {
	return []llm.MockResponseEntry{
		{Pattern: "baseline probe", FollowUpText: "Baseline captured."},
		{
			Pattern: "load deferred probe",
			ToolCalls: []llm.MockToolCall{
				{ID: "load-1", Name: "request_tools", Args: map[string]any{"need": "scan_query and code_rewrite"}},
			},
			FollowUpText: "Loaded deferred tools.",
		},
	}
}

func ct02MarshalToolDefsBytes(t *testing.T, metas []tools.ToolMeta) int {
	t.Helper()
	views := make([]ct02WireToolDef, 0, len(metas))
	for _, meta := range metas {
		views = append(views, ct02WireToolDef{
			Name:        meta.Name,
			Description: meta.Description,
			Parameters:  meta.ArgsSchema,
		})
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	testutil.FailErr(t, "marshal wire tool defs", enc.Encode(views))
	// Strip trailing newline added by json.Encoder.Encode.
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	return len(raw)
}

func ct02PerToolBytes(t *testing.T, metas []tools.ToolMeta) map[string]int {
	t.Helper()
	out := make(map[string]int, len(metas))
	for _, meta := range metas {
		out[meta.Name] = ct02MarshalToolDefsBytes(t, []tools.ToolMeta{meta})
	}
	return out
}

func ct02MeasurePromptBytes(req modelcall.CompletionRequest) (systemBytes, hostInjectBytes int) {
	for _, msg := range req.Messages {
		if msg.Role == api.MessageRoleSystem {
			systemBytes += ct02MessageBytes(msg)
			continue
		}
		if msg.Origin == api.MessageOriginHost || msg.Authority == api.ContentAuthoritySystem || msg.Authority == api.ContentAuthorityDeveloper {
			hostInjectBytes += ct02MessageBytes(msg)
		}
	}
	return systemBytes, hostInjectBytes
}

func ct02MessageBytes(msg api.Message) int {
	if len(msg.ContentParts) == 0 {
		return len(msg.Content)
	}
	total := 0
	for _, part := range msg.ContentParts {
		total += len(part.Content)
	}
	return total
}

func ct02WriteOverridePack(t *testing.T, packID, depPack, profileFile, profileYAML string) string {
	t.Helper()
	dir := t.TempDir()
	extYAML := fmt.Sprintf(`manifest_version: 1
id: %s
name: CT02 Baseline Fixture
version: 1.0.0
compatibility:
  extension_api: "^1.0.0"
dependencies:
  %s:
    version: "^1.0.0"
`, packID, depPack)
	testutil.FailErr(t, "write extension.yaml", os.WriteFile(filepath.Join(dir, "extension.yaml"), []byte(extYAML), 0o600))
	profDir := filepath.Join(dir, "tools", "profiles")
	testutil.FailErr(t, "mkdir tools/profiles", os.MkdirAll(profDir, 0o700))
	testutil.FailErr(t, "write profile yaml", os.WriteFile(filepath.Join(profDir, profileFile), []byte(profileYAML), 0o600))
	return dir
}

func ct02RunCase(t *testing.T, spec ct02CaseSpec) ct02BaselineRow {
	t.Helper()
	ctx := t.Context()
	cfg := &llm.MockConfig{Responses: ct02MockResponses()}
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(cfg))
	var dec decide.Decider = &decidetest.Fake{}
	if spec.DeciderAbsent {
		dec = decide.Absent{}
	}
	opts := []Option{
		WithLLMClient(rec),
		WithDecider(dec),
		WithoutCoordinatorLoop(),
	}
	if len(spec.InstalledPacks) > 0 {
		opts = append(opts, WithInstalledPack(spec.InstalledPacks...))
	}
	if spec.CustomSurface != "" {
		wfID := "ct02-surface-" + spec.CustomSurface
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
	createReq := api.CreateSessionRequest{
		Posture: posture,
		Mode:    &mode,
	}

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
		testutil.FailErr(t, "detach root for rootless case", err)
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
			Request:         "baseline probe",
		})
		testutil.FailErr(t, "start workflow "+spec.WorkflowID, err)
	}

	targetSess := sess
	var workerJobID string
	if spec.WorkerAgent != "" {
		child, spawnErr := h.Sessions.Manager.Workers.SpawnChild(ctx, sess.ID, api.SpawnChildRequest{
			AgentType: spec.WorkerAgent,
			Prompt:    "baseline probe",
		})
		testutil.FailErr(t, "spawn worker "+spec.WorkerAgent, spawnErr)
		targetSess = child
		workerJobID = "ct02-job-" + spec.WorkerAgent
		_, err = h.DB.ExecContext(ctx,
			`INSERT INTO worker_jobs (id, project_id, workspace_path, parent_session_id, child_session_id, agent_type, prompt, brief, execution_target, status, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, 'baseline probe', 'baseline probe', 'local', 'running', ?)`,
			workerJobID, sess.ProjectID, dir, sess.ID, child.ID, spec.WorkerAgent, time.Now().UTC().Format(time.RFC3339),
		)
		testutil.FailErr(t, "insert worker_jobs row "+spec.WorkerAgent, err)
	}

	presence := ct02SeedLiveResource(t, h, targetSess, dir, spec.LiveResource)

	in := promptinput.Input{Text: "baseline probe"}
	if spec.ToolProfile != "" {
		in.ToolProfile = spec.ToolProfile
	}
	if workerJobID != "" {
		in.WorkerJobID = workerJobID
		in.WorkerAssignment = true
	}
	_, err = h.Sessions.Manager.Submissions.Input(ctx, targetSess.ID, in)
	testutil.FailErr(t, "submit prompt "+spec.ID, err)

	reqs := conversationRequests(rec)
	if len(reqs) == 0 {
		t.Fatalf("%s: no conversation completion requests recorded", spec.ID)
	}
	req := reqs[0]

	stored, err := h.Store.Sessions.Get(ctx, targetSess.ID)
	testutil.FailErr(t, "reload session", err)

	profileID := req.Debug.ProfileID
	if profileID == "" {
		profileID = prompts.CoordinatorProfileID
	}
	surfaceID := req.Debug.Surface

	toolReach, deferredCount := ct02ClassifyToolReach(t, h, stored, profileID, surfaceID, rootCount, presence, req.Tools)
	formReach := ct02ClassifyCommandForms(t, h, stored, profileID, surfaceID, req.Tools)
	sysBytes, injectBytes := ct02MeasurePromptBytes(req)

	return ct02BaselineRow{
		CaseID:            spec.ID,
		ProfileID:         profileID,
		SurfaceID:         surfaceID,
		Mode:              stored.Mode,
		Posture:           stored.Posture,
		RootCount:         rootCount,
		ToolCount:         len(req.Tools),
		DeferredCount:     deferredCount,
		SystemPromptBytes: sysBytes,
		HostInjectBytes:   injectBytes,
		ToolDefsBytes:     ct02MarshalToolDefsBytes(t, req.Tools),
		ToolReach:         toolReach,
		FormReach:         formReach,
		PerToolBytes:      ct02PerToolBytes(t, req.Tools),
	}
}

func ct02SeedLiveResource(t *testing.T, h *Harness, sess *api.Session, projectDir, kind string) toolcontract.ResourcePresence {
	t.Helper()
	if kind == "" {
		return toolcontract.ResourcePresence{}
	}
	ctx := t.Context()
	bg := h.Sessions.Manager.Processes.Background
	held := h.Sessions.Manager.Processes.Held
	runner := hostcmd.NewRunner()

	startJob := func(cmd string) string {
		req := hostcmd.Request{
			ProjectDir: projectDir,
			Launch:     lycexec.HostLaunch("ct02 baseline job"),
			Stages:     []lycexec.Stage{{Name: "/bin/sh", Args: []string{"-c", cmd}}},
		}
		handle, err := bg.StartPipeline(ctx, bgprocess.PipelineSpec{
			SessionID: sess.ID,
			ProjectID: sess.ProjectID,
			Request:   req,
			Runner:    runner,
			Mode:      bgprocess.JobModeBackground,
		})
		testutil.FailErr(t, "start background job", err)
		t.Cleanup(func() { _, _ = bg.Lifecycle.Stop(sess.ID, handle, bgprocess.TerminationAppQuit) })
		return handle
	}
	startPTY := func(cmd string) string {
		req := hostcmd.Request{
			ProjectDir: projectDir,
			Launch:     lycexec.HostLaunch("ct02 baseline pty"),
			Stages:     []lycexec.Stage{{Name: "/bin/sh", Args: []string{"-c", cmd}}},
		}
		handle, err := bg.Terminal.StartPTY(ctx, sess.ID, sess.ID, sess.ProjectID, req, runner, lycexec.WinSize{}, confine.SpawnFacts{})
		testutil.FailErr(t, "start pty", err)
		t.Cleanup(func() { _, _ = bg.Terminal.ClosePTY(sess.ID, handle) })
		return handle
	}

	switch kind {
	case "active_job":
		handle := startJob("sleep 30")
		known, running := bg.State(sess.ID, handle)
		if !known || !running || !bg.HasPipelineHandles(sess.ID) {
			t.Fatalf("active_job: expected running job handle (known=%v running=%v hasHandles=%v)", known, running, bg.HasPipelineHandles(sess.ID))
		}
		return toolcontract.ResourcePresence{CommandJobs: true}
	case "retained_job":
		handle := startJob("echo done")
		settled := false
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			known, running := bg.State(sess.ID, handle)
			if known && !running && len(bg.ActiveJobs(sess.ID)) == 0 && bg.HasPipelineHandles(sess.ID) {
				settled = true
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !settled {
			known, running := bg.State(sess.ID, handle)
			t.Fatalf("retained_job: job did not settle before timeout (known=%v running=%v active=%d hasHandles=%v)",
				known, running, len(bg.ActiveJobs(sess.ID)), bg.HasPipelineHandles(sess.ID))
		}
		return toolcontract.ResourcePresence{CommandJobs: true}
	case "active_pty":
		_ = startPTY("sleep 30")
		if bg.CountLivePTYs(sess.ID) == 0 || !bg.HasPTYHandles(sess.ID) {
			t.Fatalf("active_pty: expected live pty handle (live=%d hasHandles=%v)", bg.CountLivePTYs(sess.ID), bg.HasPTYHandles(sess.ID))
		}
		return toolcontract.ResourcePresence{Terminals: true}
	case "retained_pty":
		_ = startPTY("echo done")
		settled := false
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if bg.CountLivePTYs(sess.ID) == 0 && bg.HasPTYHandles(sess.ID) {
				settled = true
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !settled {
			t.Fatalf("retained_pty: pty did not exit before timeout (live=%d hasHandles=%v)", bg.CountLivePTYs(sess.ID), bg.HasPTYHandles(sess.ID))
		}
		return toolcontract.ResourcePresence{Terminals: true}
	case "active_held_call":
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		out, err := held.Run(ctx, heldcall.Spec{
			DisplayTitle: "ct02 baseline held",
			ProjectID:    sess.ProjectID,
			SessionID:    sess.ID,
			ToolCallID:   "held-active-1",
			Tool:         "command",
			Budget:       5 * time.Millisecond,
		}, func(runCtx context.Context) heldcall.Settled {
			select {
			case <-release:
			case <-runCtx.Done():
			}
			return heldcall.Settled{Tool: "command", Content: "done", Outcome: api.ToolResultOutcomeCompleted}
		})
		testutil.FailErr(t, "held.Run active", err)
		st, stErr := held.Status(sess.ID, out.Handle)
		testutil.FailErr(t, "held.Status active", stErr)
		if out.Handle == "" || !st.Known || !st.Running || st.Settled != nil || !held.HasHandles(sess.ID) {
			t.Fatalf("active_held_call: expected running held call, got out=%+v status=%+v hasHandles=%v", out, st, held.HasHandles(sess.ID))
		}
		return toolcontract.ResourcePresence{HeldCalls: true}
	case "retained_held_call":
		release := make(chan struct{})
		out, err := held.Run(ctx, heldcall.Spec{
			DisplayTitle: "ct02 baseline held retained",
			ProjectID:    sess.ProjectID,
			SessionID:    sess.ID,
			ToolCallID:   "held-retained-1",
			Tool:         "command",
			Budget:       5 * time.Millisecond,
		}, func(runCtx context.Context) heldcall.Settled {
			select {
			case <-release:
			case <-runCtx.Done():
			}
			return heldcall.Settled{Tool: "command", Content: "settled", Outcome: api.ToolResultOutcomeCompleted}
		})
		testutil.FailErr(t, "held.Run retained", err)
		if out.Handle == "" {
			t.Fatalf("retained_held_call: expected held handle, got %+v", out)
		}
		close(release)
		settled := false
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			st, stErr := held.Status(sess.ID, out.Handle)
			if stErr == nil && st.Known && !st.Running && st.Settled != nil && held.HasHandles(sess.ID) {
				settled = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !settled {
			st, _ := held.Status(sess.ID, out.Handle)
			t.Fatalf("retained_held_call: call did not settle before timeout (status=%+v hasHandles=%v)", st, held.HasHandles(sess.ID))
		}
		return toolcontract.ResourcePresence{HeldCalls: true}
	case "active_job_and_pty":
		jobHandle := startJob("sleep 30")
		_ = startPTY("sleep 30")
		known, running := bg.State(sess.ID, jobHandle)
		if !known || !running || bg.CountLivePTYs(sess.ID) == 0 {
			t.Fatalf("active_job_and_pty: expected live job and pty (jobKnown=%v jobRunning=%v livePTYs=%d)", known, running, bg.CountLivePTYs(sess.ID))
		}
		return toolcontract.ResourcePresence{CommandJobs: true, Terminals: true}
	default:
		t.Fatalf("unknown live resource kind %q", kind)
		return toolcontract.ResourcePresence{}
	}
}

// ct02ClassifyToolReach classifies turn-0 offered tools from recorded req.Tools
// and classifies non-offered tools from the compiled surface/profile plan
// (deferred+loadable is plan-inferred; see TestCT02BaselineObservedReach for
// strictly observed request_tools loads and runtime dispatch/denial behavior).
func ct02ClassifyToolReach(
	t *testing.T,
	h *Harness,
	sess *api.Session,
	profileID, surfaceID string,
	rootCount int,
	presence toolcontract.ResourcePresence,
	offeredMetas []tools.ToolMeta,
) (map[string]string, int) {
	t.Helper()
	ctx := t.Context()
	offered := make(map[string]bool, len(offeredMetas))
	for _, m := range offeredMetas {
		offered[m.Name] = true
	}
	hasRequestTools := offered["request_tools"]

	profiles := h.Sessions.Manager.Profiles.ForSession(ctx, sess)
	var prof sandbox.ToolProfile
	for _, p := range profiles {
		if p.ID == profileID {
			prof = p
			break
		}
	}

	listCtx := ctx
	if surfaceID != "" {
		listCtx = toolpolicy.WithCoordinatorSurface(ctx, surfaceID)
	}
	listed := h.Sessions.Manager.Coordinator.Guards.Policy().ListForPrompt(listCtx, sess, profileID)
	listedMap := make(map[string]tools.ToolMeta, len(listed))
	for _, m := range listed {
		listedMap[m.Name] = m
	}

	deferredSet := map[string]bool{}
	if profileID == prompts.CoordinatorProfileID && surfaceID != "" {
		plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surfaceID}, rootCount)
		testutil.FailErr(t, "CompileToolPlan "+surfaceID, err)
		plan = plan.Promote(toolcontract.Implied(presence)...)
		if rootCount == 0 {
			for _, name := range plan.AddressableNames() {
				if toolscope.RequiresProjectRoots(name) {
					plan = plan.Without(name)
				}
			}
		}
		if sess.Mode == api.SessionModeAsk {
			for _, name := range plan.AddressableNames() {
				if meta, ok := listedMap[name]; !ok || !tools.AllowedInAsk(meta) {
					plan = plan.Without(name)
				}
			}
		}
		for _, name := range plan.DeferredNames() {
			if _, ok := listedMap[name]; ok && !offered[name] {
				deferredSet[name] = true
			}
		}
	} else {
		for _, m := range listed {
			if m.Deferred && !offered[m.Name] {
				deferredSet[m.Name] = true
			}
		}
	}

	out := make(map[string]string, len(ct02TrackedTools))
	for _, name := range ct02TrackedTools {
		switch {
		case offered[name]:
			out[name] = "offered"
		case prof.ToolDenied(name):
			out[name] = "denied(profile)"
		case deferredSet[name]:
			if hasRequestTools {
				out[name] = "deferred+loadable"
			} else {
				out[name] = "deferred"
			}
		case sess.Mode == api.SessionModeAsk && prof.ToolAllowed(name):
			if def, ok := h.ToolRegistry.Definition(name); ok && !tools.AllowedInAsk(def.Meta) {
				out[name] = "denied(ask)"
			} else {
				out[name] = "absent"
			}
		case rootCount == 0 && toolscope.RequiresProjectRoots(name) && prof.ToolAllowed(name):
			out[name] = "denied(rootless)"
		default:
			out[name] = "absent"
		}
	}
	return out, len(deferredSet)
}

func ct02ClassifyCommandForms(
	t *testing.T,
	h *Harness,
	sess *api.Session,
	profileID, surfaceID string,
	offeredMetas []tools.ToolMeta,
) map[string]string {
	t.Helper()
	ctx := t.Context()
	offeredCommand := false
	for _, m := range offeredMetas {
		if m.Name == "command" {
			offeredCommand = true
			break
		}
	}
	profiles := h.Sessions.Manager.Profiles.ForSession(ctx, sess)
	var prof sandbox.ToolProfile
	for _, p := range profiles {
		if p.ID == profileID {
			prof = p
			break
		}
	}
	effects, err := surfacecatalog.AdmittedCommandEffects(profiles, profileID, surfaceID)
	testutil.FailErr(t, "AdmittedCommandEffects", err)
	mutationBit, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	testutil.FailErr(t, "mutation effect bit", err)

	out := make(map[string]string, len(ct02TrackedCommandForms))
	for _, form := range ct02TrackedCommandForms {
		ids, idErr := toolcontract.CommandPolicyIdentities(form)
		testutil.FailErr(t, "CommandPolicyIdentities "+form, idErr)
		deniedByProfile := false
		missingFormTool := false
		for candidate := range ids.All {
			if prof.ToolDenied(candidate) {
				deniedByProfile = true
			}
			if len(prof.Tools) > 0 && toolcontract.CommandFormTool(candidate) && !prof.ToolAllowed(candidate) {
				missingFormTool = true
			}
		}
		switch {
		case deniedByProfile:
			out[form] = "denied(profile)"
		case !offeredCommand:
			out[form] = "absent(no_cmd)"
		case sess.Mode == api.SessionModeAsk:
			out[form] = "denied(ask)"
		case missingFormTool:
			out[form] = "absent(profile)"
		case !effects.Allows(mutationBit):
			out[form] = "denied(effect)"
		default:
			out[form] = "offered(cmd)"
		}
	}
	return out
}

func ct02BaselineSpecs(t *testing.T) []ct02CaseSpec {
	t.Helper()

	coordDenyPack := ct02WriteOverridePack(t, "fixture/ct02-coord-deny", "painted-wolf/platform", "ct02_coord_deny.yaml", `id: ct02_coord_deny
description: CT02 explicit deny coordinator-like fixture
command_effects: [read_only, mutation, external_exec, network_egress]
tools:
  code_rewrite: true
  survey_repo: sticky
  summarize: sticky
  recall: sticky
  pack_board: sticky
  read_findings: sticky
  read_review: sticky
  update_progress: sticky
  task: sticky
  worker_history: sticky
  source_history: sticky
  scan_pack: sticky
  scan_list: true
  scan_summary: true
  scan_query: true
  scan_compare: true
  wait: sticky
  watch: sticky
  command: sticky
  python: sticky
  command_output: true
  command_stop: true
  held_result: true
  held_stop: true
  skills_read: sticky
  ask_user: sticky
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
watch_conditions: [next_worker_done, all_workers_idle, overlay_promote_pending, worker_decision_needed, worker_failed, scan_done, process_done, process_output, http_ready, port_ready, file_change, git_ref, timer]
`)

	workerDenyPack := ct02WriteOverridePack(t, "fixture/ct02-worker-deny", "painted-wolf/platform", "ct02_worker_deny.yaml", `id: ct02_worker_deny
description: CT02 explicit deny worker fixture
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

	return []ct02CaseSpec{
		// Core coordinator surfaces (including compact-native implement_investigate and decider-absent fallback)
		{ID: "coord:implement_investigate", Posture: api.SessionPostureBuild},
		{ID: "coord:implement_investigate_decider_absent", Posture: api.SessionPostureBuild, DeciderAbsent: true},
		{ID: "coord:observe_investigate", Posture: api.SessionPostureVet, CustomSurface: "observe_investigate"},
		{ID: "coord:implement_routing", Posture: api.SessionPostureBuild, CustomSurface: "implement_routing"},
		{ID: "coord:implement_dispatch", Posture: api.SessionPostureBuild, CustomSurface: "implement_dispatch"},
		{ID: "coord:implement_synthesis", Posture: api.SessionPostureBuild, CustomSurface: "implement_synthesis"},
		{ID: "coord:implement_overlay_promote", Posture: api.SessionPostureBuild, CustomSurface: "implement_overlay_promote"},
		{ID: "coord:implement_overlay_review", Posture: api.SessionPostureBuild, CustomSurface: "implement_overlay_review"},
		{ID: "coord:implement_park", Posture: api.SessionPostureBuild, CustomSurface: "implement_park"},
		{ID: "coord:orchestrate_plan", Posture: api.SessionPostureBuild, CustomSurface: "orchestrate_plan"},
		{ID: "coord:recon_reconcile", Posture: api.SessionPostureBuild, CustomSurface: "recon_reconcile"},
		{ID: "coord:workflow_compose", Posture: api.SessionPostureBuild, CustomSurface: "workflow_compose"},
		// Plan workflow surfaces
		{ID: "plan:plan_stub", Posture: api.SessionPostureBuild, WorkflowID: "plan", WorkflowVersion: "1.0.1"},
		{ID: "plan:plan_research", Posture: api.SessionPostureBuild, CustomSurface: "plan_research"},
		{ID: "plan:plan_approve", Posture: api.SessionPostureBuild, CustomSurface: "plan_approve"},
		{ID: "plan:plan_review", Posture: api.SessionPostureBuild, CustomSurface: "plan_review"},
		{ID: "plan:plan_execute", Posture: api.SessionPostureBuild, CustomSurface: "plan_execute"},
		// Review & security workflow surfaces
		{ID: "review:review_adjudicate", Posture: api.SessionPostureBuild, CustomSurface: "review_adjudicate"},
		{ID: "review:decision_adjudicate", Posture: api.SessionPostureBuild, CustomSurface: "decision_adjudicate"},
		{ID: "security:observe_investigate", Posture: api.SessionPostureBuild, WorkflowID: "security-survey", WorkflowVersion: "2.0.1"},
		{ID: "security:observe_plan", Posture: api.SessionPostureBuild, CustomSurface: "observe_plan"},
		{ID: "security:survey_execute", Posture: api.SessionPostureBuild, CustomSurface: "survey_execute"},
		{ID: "security:observe_synthesis", Posture: api.SessionPostureBuild, CustomSurface: "observe_synthesis"},
		{ID: "coord:await_user", Posture: api.SessionPostureBuild, CustomSurface: "await_user"},
		{ID: "coord:await_host", Posture: api.SessionPostureBuild, CustomSurface: "await_host"},
		// Ask mode (plain + workflow phase promotion) & rootless
		{ID: "ask:plain", Posture: api.SessionPostureBuild, Mode: api.SessionModeAsk},
		{ID: "ask:workflow_recon", Posture: api.SessionPostureBuild, Mode: api.SessionModeAsk, WorkflowID: "recon-pack", WorkflowVersion: "1.0.1"},
		{ID: "ask:workflow_observe_plan", Posture: api.SessionPostureBuild, Mode: api.SessionModeAsk, CustomSurface: "observe_plan"},
		{ID: "rootless:investigate", Posture: api.SessionPostureBuild, Rootless: true},
		// Live-resource states on implement_investigate
		{ID: "live:active_job", Posture: api.SessionPostureBuild, LiveResource: "active_job"},
		{ID: "live:retained_job", Posture: api.SessionPostureBuild, LiveResource: "retained_job"},
		{ID: "live:active_pty", Posture: api.SessionPostureBuild, LiveResource: "active_pty"},
		{ID: "live:retained_pty", Posture: api.SessionPostureBuild, LiveResource: "retained_pty"},
		{ID: "live:active_held_call", Posture: api.SessionPostureBuild, LiveResource: "active_held_call"},
		{ID: "live:retained_held_call", Posture: api.SessionPostureBuild, LiveResource: "retained_held_call"},
		// Editor & restricted worker profiles
		{ID: "editor:editor_file", Posture: api.SessionPostureBuild, ToolProfile: "editor_file"},
		{ID: "worker:implement", Posture: api.SessionPostureBuild, WorkerAgent: orchestration.ProfileImplementer},
		{ID: "worker:explore_readonly", Posture: api.SessionPostureBuild, WorkerAgent: orchestration.ProfileRepoResearcher},
		{ID: "worker:worker_readonly", Posture: api.SessionPostureBuild, ToolProfile: "worker_readonly"},
		{ID: "worker:plan_review_readonly", Posture: api.SessionPostureBuild, WorkerAgent: "plan-reviewer"},
		{ID: "worker:plan_write_only", Posture: api.SessionPostureBuild, WorkerAgent: "plan-writer"},
		{ID: "worker:web_research", Posture: api.SessionPostureBuild, WorkerAgent: "web-researcher"},
		// Explicit denies & project profile overrides
		{ID: "override:coord_explicit_deny", Posture: api.SessionPostureBuild, ToolProfile: "ct02_coord_deny", LiveResource: "active_job_and_pty", InstalledPacks: []string{coordDenyPack}},
		{ID: "override:worker_explicit_deny", Posture: api.SessionPostureBuild, ToolProfile: "ct02_worker_deny", InstalledPacks: []string{workerDenyPack}},
		{ID: "override:project_custom_docs", Posture: api.SessionPostureBuild, ToolProfile: "example_docs_only", InstalledPacks: []string{docsWriterPack}},
	}
}

func TestCT02BaselineMatrix(t *testing.T) {
	specs := ct02BaselineSpecs(t)
	rows := make([]ct02BaselineRow, 0, len(specs))
	byID := make(map[string]ct02BaselineRow, len(specs))
	for _, spec := range specs {
		var row ct02BaselineRow
		t.Run(spec.ID, func(t *testing.T) {
			row = ct02RunCase(t, spec)
		})
		if row.CaseID != "" {
			rows = append(rows, row)
			byID[row.CaseID] = row
		}
	}

	// Emit observed matrix and bytes before asserting expectations so any drift on main is recorded.
	if testing.Verbose() {
		ct02LogObservedMatrix(t, rows)
		ct02LogObservedBytes(t, rows)
	}

	// Verify live request_tools loading on implement_investigate promotes deferred tools.
	t.Run("live_request_tools_load", func(t *testing.T) {
		ctx := t.Context()
		cfg := &llm.MockConfig{Responses: ct02MockResponses()}
		rec := llmtest.NewRecordingClient(llm.NewMockProvider(cfg))
		h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
		h.Start(t)
		dir := t.TempDir()
		WriteTestProjectApprovalsAllowWrite(t, dir)
		_ = WriteImplementFixture(t, dir)
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
		testutil.FailErr(t, "create session", err)
		_, err = h.Sessions.Manager.Submissions.Input(ctx, sess.ID, promptinput.Input{Text: "load deferred probe"})
		testutil.FailErr(t, "submit load deferred probe", err)
		reqs := conversationRequests(rec)
		if len(reqs) < 2 {
			t.Fatalf("expected >= 2 requests for request_tools turn, got %d", len(reqs))
		}
		hasTool := func(req modelcall.CompletionRequest, name string) bool {
			for _, m := range req.Tools {
				if m.Name == name {
					return true
				}
			}
			return false
		}
		if hasTool(reqs[0], "scan_query") || hasTool(reqs[0], "code_rewrite") {
			t.Fatalf("turn 0 unexpectedly offered scan_query or code_rewrite before request_tools")
		}
		if !hasTool(reqs[len(reqs)-1], "scan_query") || !hasTool(reqs[len(reqs)-1], "code_rewrite") {
			t.Fatalf("post-request_tools turn did not offer scan_query and code_rewrite")
		}
	})

	// Core baseline invariants on pinned origin/main.
	inv := byID["coord:implement_investigate"]
	if inv.ToolReach["source_history"] != "offered" {
		t.Fatalf("implement_investigate source_history = %q, want offered", inv.ToolReach["source_history"])
	}
	for _, deferredName := range []string{"command_output", "terminal_read", "scan_query", "code_rewrite"} {
		if inv.ToolReach[deferredName] != "deferred+loadable" {
			t.Fatalf("implement_investigate %s = %q, want deferred+loadable", deferredName, inv.ToolReach[deferredName])
		}
	}
	for _, form := range ct02TrackedCommandForms {
		if inv.FormReach[form] != "offered(cmd)" {
			t.Fatalf("implement_investigate cmd:%s = %q, want offered(cmd)", form, inv.FormReach[form])
		}
	}
	if byID["live:active_job"].ToolReach["command_output"] != "offered" || byID["live:retained_job"].ToolReach["command_output"] != "offered" {
		t.Fatalf("live/retained job did not promote command_output: active=%q retained=%q",
			byID["live:active_job"].ToolReach["command_output"], byID["live:retained_job"].ToolReach["command_output"])
	}
	if byID["live:active_pty"].ToolReach["terminal_read"] != "offered" || byID["live:retained_pty"].ToolReach["terminal_read"] != "offered" {
		t.Fatalf("live/retained pty did not promote terminal_read: active=%q retained=%q",
			byID["live:active_pty"].ToolReach["terminal_read"], byID["live:retained_pty"].ToolReach["terminal_read"])
	}
	if byID["live:active_held_call"].ToolReach["held_result"] != "offered" || byID["live:retained_held_call"].ToolReach["held_result"] != "offered" {
		t.Fatalf("live/retained held call did not promote held_result: active=%q retained=%q",
			byID["live:active_held_call"].ToolReach["held_result"], byID["live:retained_held_call"].ToolReach["held_result"])
	}
	denyCoord := byID["override:coord_explicit_deny"]
	for _, denied := range []string{"command_output", "terminal_read", "scan_query", "source_history", "code_rewrite"} {
		if denyCoord.ToolReach[denied] != "denied(profile)" {
			t.Fatalf("override:coord_explicit_deny %s = %q, want denied(profile)", denied, denyCoord.ToolReach[denied])
		}
	}
	for _, form := range ct02TrackedCommandForms {
		if denyCoord.FormReach[form] != "denied(profile)" {
			t.Fatalf("override:coord_explicit_deny cmd:%s = %q, want denied(profile)", form, denyCoord.FormReach[form])
		}
	}
}

func ct02LogObservedMatrix(t *testing.T, rows []ct02BaselineRow) {
	t.Helper()
	headerCols := append([]string{"case_id", "profile", "surface", "mode", "roots"}, ct02TrackedTools...)
	for _, f := range ct02TrackedCommandForms {
		headerCols = append(headerCols, "cmd:"+f)
	}
	var sb strings.Builder
	sb.WriteString("\n=== CT02 BASELINE PERMISSION & OFFER MATRIX ===\n")
	sb.WriteString(strings.Join(headerCols, "\t") + "\n")
	for _, row := range rows {
		cols := []string{
			row.CaseID,
			row.ProfileID,
			row.SurfaceID,
			string(row.Mode),
			fmt.Sprintf("%d", row.RootCount),
		}
		for _, tool := range ct02TrackedTools {
			cols = append(cols, row.ToolReach[tool])
		}
		for _, form := range ct02TrackedCommandForms {
			cols = append(cols, row.FormReach[form])
		}
		sb.WriteString(strings.Join(cols, "\t") + "\n")
	}
	t.Log(sb.String())
}

func ct02LogObservedBytes(t *testing.T, rows []ct02BaselineRow) {
	t.Helper()
	var sb strings.Builder
	sb.WriteString("\n=== CT02 BASELINE PROMPT & TOOL DEFINITIONS BYTES ===\n")
	sb.WriteString("case_id\tprofile\tsurface\tmode\troots\ttool_count\tdeferred_count\tsystem_prompt_bytes\thost_inject_bytes\ttool_defs_bytes\n")
	for _, row := range rows {
		sb.WriteString(fmt.Sprintf("%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\n",
			row.CaseID, row.ProfileID, row.SurfaceID, row.Mode, row.RootCount,
			row.ToolCount, row.DeferredCount, row.SystemPromptBytes, row.HostInjectBytes, row.ToolDefsBytes))
	}

	sb.WriteString("\n=== CT02 TRACKED TOOL SCHEMA BYTES (COMPACT WIRE JSON) ===\n")
	sb.WriteString("tool\tbytes\tsource_case\n")
	toolBytes := map[string]int{}
	toolSource := map[string]string{}
	for _, row := range rows {
		for _, name := range ct02TrackedTools {
			if _, seen := toolBytes[name]; seen {
				continue
			}
			if b, ok := row.PerToolBytes[name]; ok {
				toolBytes[name] = b
				toolSource[name] = row.CaseID
			}
		}
	}
	sortedTracked := slices.Clone(ct02TrackedTools)
	slices.Sort(sortedTracked)
	for _, name := range sortedTracked {
		if b, ok := toolBytes[name]; ok {
			sb.WriteString(fmt.Sprintf("%s\t%d\t%s\n", name, b, toolSource[name]))
		} else {
			sb.WriteString(fmt.Sprintf("%s\t0\t(not_offered_in_any_case)\n", name))
		}
	}
	t.Log(sb.String())
}
