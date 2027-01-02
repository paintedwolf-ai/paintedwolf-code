package oar

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

func compileTestRuleYAML(t *testing.T, loader *Loader, code, src string) *Rule {
	t.Helper()
	var raw map[string]any
	testutil.FailErr(t, "yaml.Unmarshal "+code, yaml.Unmarshal([]byte(src), &raw))
	rule, _, err := loader.parseRule(code, raw)
	testutil.FailErr(t, "parseRule "+code, err)
	return rule
}

func TestHostBindingsCoverEveryDeclaredFactWithZeroExemptions(t *testing.T) {
	decl := InstalledEngineDeclaration()
	if decl == nil {
		t.Fatal("InstalledEngineDeclaration returned nil")
	}
	env, err := decl.Environment()
	testutil.FailErr(t, "Environment", err)

	bindings, err := HostBindings(decl)
	testutil.FailErr(t, "HostBindings", err)

	for name, factDecl := range env.Facts {
		regs := bindings.FactBindings(name)
		if len(regs) == 0 {
			t.Errorf("declared fact %s (%s) has no host binding", name, factDecl.Type)
			continue
		}
		for _, reg := range regs {
			if reg.FactType != factDecl.Type {
				t.Errorf("fact %s binding type = %s, want %s", name, reg.FactType, factDecl.Type)
			}
		}
	}
	for name := range env.Functions {
		if len(bindings.FunctionBindings(name)) == 0 {
			t.Errorf("declared function %s has no host binding", name)
		}
	}

	// Prove omitting any real authoritative registration — including authoritative facts
	// declared in oar-profile.yaml — fails assembly without opening a diagnostic route.
	regs, err := buildHostBindingRegistrations(decl, env)
	testutil.FailErr(t, "buildHostBindingRegistrations", err)
	for _, omit := range []string{
		"paintedwolf.batch_phase",
		"paintedwolf.tool_is_state",
		"paintedwolf.offered_tools",
		"paintedwolf.revision_change_observed",
		"paintedwolf.command_loader_call",
		"paintedwolf.capability_contract_known",
		"paintedwolf.next_steps",
		"paintedwolf.database_resume",
		"paintedwolf.reason_cause",
		"paintedwolf.reason_fix",
		"paintedwolf.credential_length",
		"paintedwolf.surface_execution_mode",
		"paintedwolf.refused_capability_families",
		"paintedwolf.git_transport_outside_sandbox",
		"paintedwolf.ssh_failure_outside_sandbox",
	} {
		omitted := make([]BindingRegistration, 0, len(regs)-1)
		for _, r := range regs {
			if r.Name == omit {
				continue
			}
			omitted = append(omitted, r)
		}
		if _, err := assembleHostBindings(decl, env, omitted); err == nil {
			t.Errorf("omitting authoritative binding %s must fail assembly without diagnostic fallback", omit)
		}
	}

	// Prove HostBindingsWithDomains rejects duplicate registrations from an extra provider.
	dupProvider := func(_ *EngineDeclaration, _ *oarcore.Environment) ([]BindingRegistration, error) {
		return []BindingRegistration{nextStepsRegistration()}, nil
	}
	if _, err := HostBindingsWithDomains(decl, dupProvider); err == nil {
		t.Fatal("duplicate external domain provider must fail assembly")
	}
}

func TestExplicitPresenceAndAnchorApplicabilitySemantics(t *testing.T) {
	decl := InstalledEngineDeclaration()
	bindings, err := decl.HostBindingSet()
	testutil.FailErr(t, "HostBindingSet", err)

	// 1. Explicit zero vs absent for paintedwolf.content_length.
	gcAbsent := NewGuardContext()
	gcAbsent.Anchor = AnchorContentOutput
	pubAbsent, _, err := publishOccurrence(gcAbsent, decl)
	testutil.FailErr(t, "publishOccurrence absent content", err)
	if pubAbsent.Present("paintedwolf.content_length") {
		t.Fatal("content_length should be absent when ContentSet is false and ContentLength is 0")
	}

	gcExplicitZero := NewGuardContext()
	gcExplicitZero.Anchor = AnchorContentOutput
	gcExplicitZero.SetContentSegments([]ContentSegment{{Content: ""}})
	pubZero, actZero, err := publishOccurrence(gcExplicitZero, decl)
	testutil.FailErr(t, "publishOccurrence explicit empty content", err)
	if !pubZero.Present("paintedwolf.content_length") || actZero["paintedwolf.content_length"] != int64(0) {
		t.Fatalf("explicit empty content: present=%v val=%v, want true / 0", pubZero.Present("paintedwolf.content_length"), actZero["paintedwolf.content_length"])
	}

	// 2. Credential facts are applicable at AnchorCredentialAssignment and rejected elsewhere.
	pubPre, err := bindings.NewPublisher(EvaluationContext{Anchor: AnchorToolPreInvoke})
	testutil.FailErr(t, "NewPublisher pre_invoke", err)
	credPubPre, err := pubPre.forSource(CredentialSourceSymbol)
	testutil.FailErr(t, "ForSource credential pre_invoke", err)
	keyCredLen := NewFactKey[int64]("paintedwolf.credential_length", oarcore.TypeInt)
	if err := PublishFact(credPubPre, keyCredLen, 16); err == nil {
		t.Fatal("publishing credential_length at tool.pre_invoke must fail applicability check")
	}

	pubCred, err := bindings.NewPublisher(EvaluationContext{Anchor: AnchorCredentialAssignment})
	testutil.FailErr(t, "NewPublisher credential.assignment", err)
	credPub, err := pubCred.forSource(CredentialSourceSymbol)
	testutil.FailErr(t, "ForSource credential", err)
	testutil.FailErr(t, "PublishFact credential_length at credential.assignment", PublishFact(credPub, keyCredLen, 16))
	if pubCred.Project()["paintedwolf.credential_length"] != int64(16) {
		t.Fatalf("credential_length = %v, want 16", pubCred.Project()["paintedwolf.credential_length"])
	}

	// 3. Disjoint anchor ownership for paintedwolf.assignment: authoritative at
	// credential.assignment, diagnostic at tool.rejected.
	gcCred := NewGuardContext()
	gcCred.Anchor = AnchorCredentialAssignment
	gcCred.Credential.Assignment = "API_TOKEN"
	gcCred.ObservationData = map[string]any{"assignment": "DIAG_OVERRIDE"}
	pubCredOcc, actCred, err := publishOccurrence(gcCred, decl)
	testutil.FailErr(t, "publishOccurrence credential.assignment", err)
	if actCred["paintedwolf.assignment"] != "API_TOKEN" || pubCredOcc.AuthorityOf("paintedwolf.assignment") != AuthorityAuthoritative {
		t.Fatalf("credential.assignment assignment=%v auth=%v, want API_TOKEN/authoritative", actCred["paintedwolf.assignment"], pubCredOcc.AuthorityOf("paintedwolf.assignment"))
	}

	gcRej := NewGuardContext()
	gcRej.Anchor = AnchorToolRejected
	gcRej.ObservationData = map[string]any{"assignment": "LEG_ASSIGNMENT"}
	pubRejOcc, actRej, err := publishOccurrence(gcRej, decl)
	testutil.FailErr(t, "publishOccurrence tool.rejected", err)
	if actRej["paintedwolf.assignment"] != "LEG_ASSIGNMENT" || pubRejOcc.AuthorityOf("paintedwolf.assignment") != AuthorityDiagnostic {
		t.Fatalf("tool.rejected assignment=%v auth=%v, want LEG_ASSIGNMENT/diagnostic", actRej["paintedwolf.assignment"], pubRejOcc.AuthorityOf("paintedwolf.assignment"))
	}
}

const domainBindingVerifyRuleYAML = `spec_version: "1.0"
id: DOMAIN_BINDING_VERIFY
on: tool.pre_invoke
kind: policy
selector: {}
effect: block
requires_facts:
  - paintedwolf.operation
  - paintedwolf.batch_phase
  - paintedwolf.scope_mode
  - paintedwolf.network_mode
  - paintedwolf.progress_open_items
  - paintedwolf.active_worker_count
  - paintedwolf.settled_processes
  - paintedwolf.reproduced_source_lines
  - paintedwolf.workers_idle
  - paintedwolf.worker_spawn_blocked
  - paintedwolf.confine_applied
  - paintedwolf.tool_is_program
  - mcp_server_id
  - mcp_tool_name
  - mcp_call_ok
when: >-
  tool == "command"
  && paintedwolf.operation == "survey_repo"
  && paintedwolf.batch_phase == "dispatch"
  && paintedwolf.scope_mode == "write"
  && paintedwolf.network_mode == "isolated"
  && paintedwolf.progress_open_items == 3
  && paintedwolf.active_worker_count == 2
  && paintedwolf.settled_processes == 4
  && paintedwolf.reproduced_source_lines == 19
  && !paintedwolf.workers_idle
  && paintedwolf.worker_spawn_blocked
  && paintedwolf.confine_applied
  && paintedwolf.tool_is_program
  && mcp_server_id == "srv-alpha"
  && mcp_tool_name == "tool-alpha"
  && mcp_call_ok
what: "domain binding verified"
cause: "phase={{ paintedwolf.batch_phase }} op={{ paintedwolf.operation }} mcp={{ mcp_server_id }}"
`

func newDomainBindingVerifyPipeline(t *testing.T) *GuardPipeline {
	t.Helper()
	loader, err := NewLoader("")
	testutil.FailErr(t, "NewLoader", err)
	rule := compileTestRuleYAML(t, loader, "DOMAIN_BINDING_VERIFY", domainBindingVerifyRuleYAML)
	pipe := NewGuardPipeline(NewRuleSet([]*Rule{rule}), loader, NewCounterStore())
	pipe.EnableAnchor(AnchorToolPreInvoke)
	return pipe
}

func TestTypedDomainProjectionSameTypeSourceSwapAndCompiledRules(t *testing.T) {
	decl := InstalledEngineDeclaration()
	pipe := newDomainBindingVerifyPipeline(t)

	type runCase struct {
		name               string
		tool               string
		nativeOp           string
		batchPhase         string
		scopeMode          string
		networkMode        string
		progressOpen       int64
		synthesisDelay     int64
		activeWorkers      int64
		settledProcs       int64
		reproducedLines    int64
		workersIdle        bool
		workerSpawnBlocked bool
		claimsCompletion   bool
		confineApplied     bool
		refusedWritePaths  []string
		refusedReadPaths   []string
		worktreeStale      []string
		mcpServerID        string
		mcpToolName        string
		mcpCallOK          bool
		wantFire           bool
	}

	cases := []runCase{
		{
			name:               "run-a-distinct-sibling-values",
			tool:               "command",
			nativeOp:           "survey_repo",
			batchPhase:         batch.PhaseDispatch,
			scopeMode:          string(api.TaskScopeModeWrite),
			networkMode:        "isolated",
			progressOpen:       3,
			synthesisDelay:     1,
			activeWorkers:      2,
			settledProcs:       4,
			reproducedLines:    19,
			workersIdle:        false,
			workerSpawnBlocked: true,
			claimsCompletion:   false,
			confineApplied:     true,
			refusedWritePaths:  []string{"/etc/hosts"},
			refusedReadPaths:   []string{"/root/.ssh/id_rsa"},
			worktreeStale:      []string{"a.go"},
			mcpServerID:        "srv-alpha",
			mcpToolName:        "tool-alpha",
			mcpCallOK:          true,
			wantFire:           true,
		},
		{
			name:               "run-b-swapped-sibling-values",
			tool:               "summarize",
			nativeOp:           "",
			batchPhase:         batch.PhaseIntegrate,
			scopeMode:          string(api.TaskScopeModeRead),
			networkMode:        "open",
			progressOpen:       1,
			synthesisDelay:     5,
			activeWorkers:      0,
			settledProcs:       2,
			reproducedLines:    7,
			workersIdle:        true,
			workerSpawnBlocked: false,
			claimsCompletion:   true,
			confineApplied:     false,
			refusedWritePaths:  []string{"/var/tmp/w"},
			refusedReadPaths:   []string{"/var/tmp/r1", "/var/tmp/r2"},
			worktreeStale:      []string{"b.go"},
			mcpServerID:        "srv-beta",
			mcpToolName:        "tool-beta",
			mcpCallOK:          false,
			wantFire:           false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gc := NewGuardContext()
			gc.Anchor = AnchorToolPreInvoke
			gc.Session.SessionID = "sess-" + tc.name
			gc.ObserveCoordinatorSessionRole()
			gc.Invocation.Tool = tc.tool
			gc.Invocation.NativeOperation = tc.nativeOp
			gc.DeriveToolClassFacts()
			gc.Workflow.BatchPhase = tc.batchPhase
			gc.Workers.ScopeMode = tc.scopeMode
			gc.Execution.NetworkMode = tc.networkMode
			gc.Progress.ProgressOpenItems = tc.progressOpen
			gc.Workers.ActiveWorkerCount = tc.activeWorkers
			gc.Execution.SettledProcesses = tc.settledProcs
			gc.Source.ReproducedSourceLines = tc.reproducedLines
			gc.Workers.WorkersIdle = tc.workersIdle
			gc.Workers.WorkerSpawnBlocked = tc.workerSpawnBlocked
			gc.Grounding.ClaimsCompletion = tc.claimsCompletion
			gc.Execution.ConfineApplied = tc.confineApplied
			gc.Refusals.RefusedWritePaths = tc.refusedWritePaths
			gc.Refusals.RefusedReadPaths = tc.refusedReadPaths
			gc.Source.WorktreeStalePaths = tc.worktreeStale
			gc.MCP.MCPServerID = tc.mcpServerID
			gc.MCP.MCPToolName = tc.mcpToolName
			gc.MCP.MCPCallOK = tc.mcpCallOK

			act, err := activationWithDeclaration(gc, decl)
			testutil.FailErr(t, "activationWithDeclaration", err)

			if act["paintedwolf.progress_open_items"] != tc.progressOpen ||
				act["paintedwolf.active_worker_count"] != tc.activeWorkers ||
				act["paintedwolf.settled_processes"] != tc.settledProcs {
				t.Fatalf("sibling int fields mismatched: open=%v active=%v settled=%v",
					act["paintedwolf.progress_open_items"],
					act["paintedwolf.active_worker_count"], act["paintedwolf.settled_processes"])
			}
			if act["paintedwolf.progress_has_one_open_item"] != (tc.progressOpen == 1) ||
				act["paintedwolf.receiving_tool_summarize"] != (tc.tool == "summarize") {
				t.Fatalf("derived bool fields mismatched: one_open=%v summarize=%v",
					act["paintedwolf.progress_has_one_open_item"], act["paintedwolf.receiving_tool_summarize"])
			}

			res, err := pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gc)
			testutil.FailErr(t, "EvaluateBlock", err)
			fired := res.Decision != nil && res.Decision.Effect == oarcore.EffectBlock
			if fired != tc.wantFire {
				t.Fatalf("fired = %v, want %v (trace=%+v)", fired, tc.wantFire, res.Trace)
			}
			if tc.wantFire && res.Decision.Copy["cause"] != "phase=dispatch op=survey_repo mcp=srv-alpha" {
				t.Fatalf("copy[cause] = %q, want phase=dispatch op=survey_repo mcp=srv-alpha", res.Decision.Copy["cause"])
			}
		})
	}
}

func TestSiblingSameTypeFieldSwapBreaksCompiledRule(t *testing.T) {
	pipe := newDomainBindingVerifyPipeline(t)
	gcSwapped := NewGuardContext()
	gcSwapped.Anchor = AnchorToolPreInvoke
	gcSwapped.Session.SessionID = "sess-swapped"
	gcSwapped.ObserveCoordinatorSessionRole()
	gcSwapped.Invocation.Tool = "command"
	gcSwapped.Invocation.NativeOperation = "survey_repo"
	gcSwapped.DeriveToolClassFacts()
	gcSwapped.Workflow.BatchPhase = batch.PhaseDispatch
	gcSwapped.Workers.ScopeMode = string(api.TaskScopeModeWrite)
	gcSwapped.Execution.NetworkMode = "isolated"
	gcSwapped.Progress.ProgressOpenItems = 1 // swapped from 3
	gcSwapped.Workers.ActiveWorkerCount = 2
	gcSwapped.Execution.SettledProcesses = 4
	gcSwapped.Source.ReproducedSourceLines = 19
	gcSwapped.Workers.WorkerSpawnBlocked = true
	gcSwapped.Execution.ConfineApplied = true
	gcSwapped.MCP.MCPServerID = "srv-alpha"
	gcSwapped.MCP.MCPToolName = "tool-alpha"
	gcSwapped.MCP.MCPCallOK = true
	resSwapped, err := pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcSwapped)
	testutil.FailErr(t, "EvaluateBlock swapped", err)
	if resSwapped.Decision != nil {
		t.Fatalf("swapped sibling int fields must not satisfy rule: %+v", resSwapped.Decision)
	}
}

func TestAuthorityPrecedenceBlocksRawPublishedAndDiagnosticSpoofing(t *testing.T) {
	decl := InstalledEngineDeclaration()
	gc := NewGuardContext()
	gc.Anchor = AnchorToolRejected
	gc.ObserveWorkerSessionRole()
	gc.Session.PermissionProfile = "worker_ro"
	gc.ObservedRejectCode = policycode.WritePathDenied
	gc.Workflow.BatchPhase = batch.PhaseSynthesize
	gc.Counters.FireCount = 5
	gc.Refusals.RefusedSocketPaths = []string{"/tmp/real.sock"}

	// Attempt to spoof via raw gc.Published (must be ignored on production occurrences).
	gc.Published["paintedwolf.batch_phase"] = "spoofed_published"
	gc.Published["paintedwolf.rejection_code"] = "SPOOFED_CODE"
	gc.Published["fire_count"] = int64(999)
	gc.Published["paintedwolf.freeform_invented"] = "should_not_appear"

	// Attempt to spoof via gc.ObservationData (diagnostic collision against authoritative
	// domain facts, engine identity, and undeclared free-form keys).
	gc.ObservationData = map[string]any{
		"rejection_code":        "DIAG_SPOOFED_CODE",
		"profile":               "diag_spoofed_profile",
		"batch_phase":           "diag_spoofed_phase",
		"socket_url_references": "diag_spoofed_socket",
		"bare_repo_scope":       true,
		"undeclared_extra_key":  "opaque_detail",
	}

	act, err := activationWithDeclaration(gc, decl)
	testutil.FailErr(t, "activationWithDeclaration", err)

	if act["paintedwolf.batch_phase"] != batch.PhaseSynthesize {
		t.Fatalf("batch_phase = %v, want %q", act["paintedwolf.batch_phase"], batch.PhaseSynthesize)
	}
	if act["paintedwolf.rejection_code"] != policycode.WritePathDenied.String() {
		t.Fatalf("rejection_code = %v, want %s", act["paintedwolf.rejection_code"], policycode.WritePathDenied)
	}
	if act["paintedwolf.tool_profile"] != "worker_ro" {
		t.Fatalf("tool_profile = %v, want worker_ro", act["paintedwolf.tool_profile"])
	}
	if act["fire_count"] != int64(5) {
		t.Fatalf("fire_count = %v, want 5", act["fire_count"])
	}
	if act["paintedwolf.bare_repo_scope"] != true {
		t.Fatalf("legitimate diagnostic flag bare_repo_scope = %v, want true", act["paintedwolf.bare_repo_scope"])
	}
	if _, exists := act["paintedwolf.undeclared_extra_key"]; exists {
		t.Fatal("undeclared diagnostic key must not be published as an OAR fact")
	}
	if _, exists := act["paintedwolf.freeform_invented"]; exists {
		t.Fatal("raw gc.Published key must not be published on production occurrences")
	}
	if sock, _ := act["paintedwolf.socket_url_references"].(string); strings.Contains(sock, "diag_spoofed_socket") {
		t.Fatalf("diagnostic metadata overrode authoritative socket_url_references: %q", sock)
	}
}

func TestLazyObservationAndCrossSessionIsolation(t *testing.T) {
	loader, err := NewLoader("")
	testutil.FailErr(t, "NewLoader", err)
	rule := compileTestRuleYAML(t, loader, "LAZY_RECOVERY_CHECK", `spec_version: "1.0"
id: LAZY_RECOVERY_CHECK
on: tool.pre_invoke
kind: policy
selector: {}
effect: warn
requires_facts:
  - paintedwolf.task_callable
when: paintedwolf.task_callable && fire_count == 0
on_fire:
  - increment_counter
what: "task callable"
`)
	pipe := NewGuardPipeline(NewRuleSet([]*Rule{rule}), loader, NewCounterStore())
	pipe.EnableAnchor(AnchorToolPreInvoke)

	gcA := NewGuardContext()
	gcA.Session.SessionID = "sess-a"
	RegisterRecoveryProvider(gcA, KeyTaskCallable, func(*GuardContext) bool { return true })
	gcB := NewGuardContext()
	gcB.Session.SessionID = "sess-b"
	RegisterRecoveryProvider(gcB, KeyTaskCallable, func(*GuardContext) bool { return false })

	resA1, err := pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcA)
	testutil.FailErr(t, "EvaluateBlock sess-a #1", err)
	if resA1.Decision == nil {
		t.Fatal("sess-a first occurrence should fire")
	}
	resB1, err := pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcB)
	testutil.FailErr(t, "EvaluateBlock sess-b #1", err)
	if resB1.Decision != nil {
		t.Fatalf("sess-b should not inherit sess-a lazy observation or counters: %+v", resB1.Decision)
	}
	resA2, err := pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcA)
	testutil.FailErr(t, "EvaluateBlock sess-a #2", err)
	if resA2.Decision != nil {
		t.Fatalf("sess-a second occurrence should see fire_count == 1 and not fire: %+v", resA2.Decision)
	}

	// A fresh session with task_callable == true must start at fire_count == 0,
	// fire once, and then be suppressed on its own second occurrence.
	gcBTrue := NewGuardContext()
	gcBTrue.Session.SessionID = "sess-b-fresh"
	RegisterRecoveryProvider(gcBTrue, KeyTaskCallable, func(*GuardContext) bool { return true })
	resBTrue1, err := pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcBTrue)
	testutil.FailErr(t, "EvaluateBlock sess-b-fresh #1", err)
	if resBTrue1.Decision == nil {
		t.Fatal("sess-b-fresh first occurrence should fire independently of sess-a counter")
	}
	resBTrue2, err := pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcBTrue)
	testutil.FailErr(t, "EvaluateBlock sess-b-fresh #2", err)
	if resBTrue2.Decision != nil {
		t.Fatalf("sess-b-fresh second occurrence should be suppressed by its own counter: %+v", resBTrue2.Decision)
	}

	// Verify wrong source symbol on lazy observation is rejected.
	gcBad := NewGuardContext()
	gcBad.Anchor = AnchorToolPreInvoke
	gcBad.publishLazyObservation(SessionSourceSymbol, "paintedwolf.task_callable", true)
	if _, err := activationWithDeclaration(gcBad, InstalledEngineDeclaration()); err == nil {
		t.Fatal("wrong source symbol for lazy observation must be rejected")
	}
}

func TestClosedFactValueVocabulariesMatchDomainSSOT(t *testing.T) {
	for _, phase := range batch.AllPhases() {
		if err := ValidateConditionFactValues(`paintedwolf.batch_phase == "`+phase+`"`, nil); err != nil {
			t.Errorf("batch_phase %q rejected: %v", phase, err)
		}
	}
	if err := ValidateConditionFactValues(`paintedwolf.batch_phase == "not_a_phase"`, nil); err == nil {
		t.Error("invalid batch_phase literal must be rejected")
	}
	for _, mode := range []api.TaskScopeMode{api.TaskScopeModeRead, api.TaskScopeModeWrite} {
		if err := ValidateConditionFactValues(`paintedwolf.scope_mode == "`+string(mode)+`"`, nil); err != nil {
			t.Errorf("scope_mode %q rejected: %v", mode, err)
		}
	}
	for _, order := range []api.WorkerPromoteOrderKind{
		api.WorkerPromoteOrderIndependent,
		api.WorkerPromoteOrderCleanIfFirst,
		api.WorkerPromoteOrderSequential,
		api.WorkerPromoteOrderCleanAfter,
	} {
		if err := ValidateConditionFactValues(`paintedwolf.promote_order == "`+string(order)+`"`, nil); err != nil {
			t.Errorf("promote_order %q rejected: %v", order, err)
		}
	}
	profile := oarcore.StandardProfiles()[oarcopy.ProfileContentSafety]
	if len(detectorFactNames) != len(profile.Facts) {
		t.Fatalf("detectorFactNames=%v does not match content-safety profile=%v", detectorFactNames, profile.Facts)
	}
	for name := range profile.Facts {
		if !isDetectorFact(name) {
			t.Errorf("content-safety profile fact %s missing from isDetectorFact", name)
		}
	}
}

func TestContextFreeProjectionRejectsScopedFactsAndUnknownRolesAcrossAnchorOrders(t *testing.T) {
	decl := InstalledEngineDeclaration()

	// Absent anchor must not gain credential-scoped or review-scoped facts.
	gcNoAnchor := NewGuardContext()
	gcNoAnchor.Credential.CredentialLength = 42
	pubNoAnchor, actNoAnchor, err := publishOccurrence(gcNoAnchor, decl)
	testutil.FailErr(t, "publishOccurrence context-free", err)
	if pubNoAnchor.Present("paintedwolf.credential_length") {
		t.Fatal("context-free projection must not publish anchor-scoped credential_length")
	}
	if _, exists := actNoAnchor["paintedwolf.credential_length"]; exists {
		t.Fatal("context-free activation must not contain anchor-scoped credential_length")
	}

	// Unknown session role must be rejected, never rewritten to empty.
	gcBadRole := NewGuardContext()
	gcBadRole.Anchor = AnchorToolPreInvoke
	gcBadRole.SessionRoleObservation = &SessionRoleObservation{sourceSymbol: SessionRoleSourceSymbol, role: "invented_role", authenticated: true}
	if act, err := ProjectActivation(gcBadRole); err == nil || act != nil {
		t.Fatalf("unknown session role at anchor must fail with nil map, got act=%v err=%v", act != nil, err)
	}
	gcBadRoleNoAnchor := NewGuardContext()
	gcBadRoleNoAnchor.SessionRoleObservation = &SessionRoleObservation{sourceSymbol: SessionRoleSourceSymbol, role: "invented_role", authenticated: true}
	if act, err := ProjectActivation(gcBadRoleNoAnchor); err == nil || act != nil {
		t.Fatalf("unknown session role in context-free projection must fail with nil map, got act=%v err=%v", act != nil, err)
	}

	// Custom catalog with reordered anchors: absent anchor must never inherit the first sorted anchor.
	customDecl := &EngineDeclaration{
		Host: "acme",
		ProfileMap: AnchorProfileMap{
			Version: "1.0",
			Core: map[string]string{
				CoreAnchorToolPreInvoke:  "zzz.pre",
				CoreAnchorToolPostInvoke: "aaa.post",
			},
			Unsupported: []string{
				CoreAnchorToolHandler, CoreAnchorAgentPostTurn, CoreAnchorAgentFinalize,
				CoreAnchorModelInput, CoreAnchorModelOutput, CoreAnchorModelToolResult,
			},
		},
		HostFacts: []HostFactDecl{
			{Name: "acme.scoped", Type: "string"},
			{Name: "acme.universal", Type: "string"},
		},
	}
	customEnv, err := customDecl.Environment()
	testutil.FailErr(t, "customDecl.Environment", err)
	keyScoped := NewFactKey[string]("acme.scoped", oarcore.TypeString)
	keyUniv := NewFactKey[string]("acme.universal", oarcore.TypeString)
	customSet, err := AssembleBindings(customEnv, []BindingRegistration{
		ScalarBinding(keyScoped, FactSource{Symbol: "acme.scoped.src", Kind: SourceTypedEvent},
			FactApplicability{Anchors: []string{"aaa.post"}}, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(keyUniv, FactSource{Symbol: "acme.univ.src", Kind: SourceTypedEvent},
			allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
	}, AssemblyOptions{})
	testutil.FailErr(t, "AssembleBindings custom reordered anchors", err)

	cfPub, err := customSet.NewContextFreePublisher("", nil)
	testutil.FailErr(t, "NewContextFreePublisher custom", err)
	scopedSP, err := cfPub.forSource("acme.scoped.src")
	testutil.FailErr(t, "ForSource acme.scoped.src", err)
	if err := PublishFact(scopedSP, keyScoped, "leaked"); err == nil {
		t.Fatal("context-free publisher must reject anchor-scoped fact even when its anchor sorts first")
	}
	univSP, err := cfPub.forSource("acme.univ.src")
	testutil.FailErr(t, "ForSource acme.univ.src", err)
	testutil.FailErr(t, "PublishFact universal in context-free", PublishFact(univSP, keyUniv, "ok"))
	if cfPub.Project()["acme.universal"] != "ok" {
		t.Fatalf("acme.universal = %v, want ok", cfPub.Project()["acme.universal"])
	}
}

func TestTypedFixtureAdapterRejectsWrongTypeWrongContextAndProtectsAuthority(t *testing.T) {
	decl := InstalledEngineDeclaration()

	// Valid fixture input passes through typed FactPublisher.
	gcOK, _ := factsToContext(map[string]any{
		"anchor":      AnchorToolPreInvoke,
		"tool":        "read",
		"batch_phase": batch.PhaseDispatch,
		"unknown_key": "must_not_publish",
	})
	actOK, err := activationWithDeclaration(gcOK, decl)
	testutil.FailErr(t, "valid fixture activation", err)
	if actOK["paintedwolf.batch_phase"] != batch.PhaseDispatch {
		t.Fatalf("batch_phase = %v, want dispatch", actOK["paintedwolf.batch_phase"])
	}
	if _, exists := actOK["paintedwolf.unknown_key"]; exists {
		t.Fatal("unknown fixture key must not be published")
	}
	if _, exists := actOK["unknown_key"]; exists {
		t.Fatal("raw unknown fixture key must not be published")
	}

	// Wrong type in fixture fails with nil activation map.
	gcWrongType, _ := factsToContext(map[string]any{
		"anchor":              AnchorToolPreInvoke,
		"progress_open_items": "not_an_int",
	})
	if act, err := activationWithDeclaration(gcWrongType, decl); err == nil || act != nil {
		t.Fatalf("wrong-type fixture must fail with nil map, got act=%v err=%v", act != nil, err)
	}

	// Wrong context in fixture (credential_length at tool.pre_invoke) fails with nil map.
	gcWrongCtx, _ := factsToContext(map[string]any{
		"anchor":            AnchorToolPreInvoke,
		"credential_length": float64(24),
	})
	if act, err := activationWithDeclaration(gcWrongCtx, decl); err == nil || act != nil {
		t.Fatalf("wrong-context fixture must fail with nil map, got act=%v err=%v", act != nil, err)
	}

	// Fixture cannot override an authoritative non-zero domain fact or engine counter.
	gcAuth, _ := factsToContext(map[string]any{
		"anchor":      AnchorToolPreInvoke,
		"batch_phase": "fixture_attempt",
		"fire_count":  float64(99),
	})
	gcAuth.Workflow.BatchPhase = batch.PhaseSynthesize
	gcAuth.Counters.FireCount = 3
	actAuth, err := activationWithDeclaration(gcAuth, decl)
	testutil.FailErr(t, "authoritative precedence over fixture", err)
	if actAuth["paintedwolf.batch_phase"] != batch.PhaseSynthesize {
		t.Fatalf("fixture overrode authoritative batch_phase: got %v", actAuth["paintedwolf.batch_phase"])
	}
	if actAuth["fire_count"] != int64(3) {
		t.Fatalf("fixture overrode engine fire_count: got %v", actAuth["fire_count"])
	}
}

func TestActivationFailurePropagatesAtActualConsumptionWithoutPartialEvaluation(t *testing.T) {
	pipe := newDomainBindingVerifyPipeline(t)

	// Invalid session role fails selector/condition consumption through the real OAR
	// error/on_error diagnostic path rather than silently evaluating a partial map.
	gcBad := NewGuardContext()
	gcBad.Session.SessionID = "sess-bad-role"
	gcBad.SessionRoleObservation = &SessionRoleObservation{sourceSymbol: SessionRoleSourceSymbol, role: "unknown_role", authenticated: true}
	gcBad.Invocation.Tool = "command"

	res, err := pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcBad)
	testutil.FailErr(t, "EvaluateBlock with invalid role", err)
	if res.Decision == nil || res.Decision.Effect != oarcore.EffectBlock {
		t.Fatalf("fail_closed rule must block on activation error, got %+v", res.Decision)
	}
	if len(res.Trace.Entries) == 0 || res.Trace.Entries[0].Outcome != TraceErrored || res.Trace.Entries[0].Error == "" {
		t.Fatalf("expected TraceErrored with diagnostic in trace, got %+v", res.Trace.Entries)
	}

	// ResolveNextSteps propagates activation failure in ResolvedSteps.Err without partial rendering.
	nsRule := &Rule{
		ID:        "NEXT_STEPS_ERR",
		NextSteps: &NextSteps{Steps: []NextStep{{Say: "fallback"}}},
	}
	steps := ResolveNextSteps(context.Background(), nsRule, gcBad)
	if steps.Err == nil {
		t.Fatal("ResolveNextSteps succeeded for invalid session role, want error")
	}
	if steps.Text != "" {
		t.Fatalf("ResolveNextSteps must not render text on activation failure, got %q", steps.Text)
	}

	// Positive control: identical context with a valid session role evaluates without error and renders next steps.
	gcValid := NewGuardContext()
	gcValid.Session.SessionID = "sess-valid-role"
	gcValid.ObserveSessionRole(gcValid.Session.SessionID, "")
	gcValid.Invocation.Tool = "command"
	validRes, err := pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcValid)
	testutil.FailErr(t, "EvaluateBlock with valid role", err)
	for _, entry := range validRes.Trace.Entries {
		if entry.Outcome == TraceErrored {
			t.Fatalf("valid session role must not error during evaluation, got %+v", entry)
		}
	}
	validSteps := ResolveNextSteps(context.Background(), nsRule, gcValid)
	if validSteps.Err != nil {
		t.Fatalf("ResolveNextSteps with valid role returned unexpected err: %v", validSteps.Err)
	}
}

func TestPresenceAndAuthorityPrecedenceDistinguishesZeroValuesFromAbsent(t *testing.T) {
	decl := InstalledEngineDeclaration()
	loader, err := NewLoader("")
	testutil.FailErr(t, "NewLoader", err)
	compileRule := func(id, reqFact, expr string) *GuardPipeline {
		t.Helper()
		raw := "spec_version: \"1.0\"\nid: " + id + "\non: tool.pre_invoke\nkind: policy\nselector: {}\neffect: block\non_error: fail_closed\nrequires_facts:\n  - " + reqFact + "\nwhen: >-\n  " + expr + "\nwhat: \"blocked\"\n"
		rule := compileTestRuleYAML(t, loader, id, raw)
		pipe := NewGuardPipeline(NewRuleSet([]*Rule{rule}), loader, NewCounterStore())
		pipe.EnableAnchor(AnchorToolPreInvoke)
		return pipe
	}

	// 1. Explicit authoritative false, 0, and "" cannot be overwritten by fixture inputs.
	gcZero := NewGuardContext()
	gcZero.Anchor = AnchorToolPreInvoke
	gcZero.FromScenario = true
	gcZero.Workers.WorkersIdle = false
	gcZero.Progress.ProgressOpenItems = 0
	gcZero.Workflow.BatchPhase = ""
	gcZero.fixtureInputs = map[string]any{
		"paintedwolf.workers_idle":        true,
		"paintedwolf.progress_open_items": int64(7),
		"paintedwolf.batch_phase":         batch.PhaseDispatch,
	}

	for _, tc := range []struct {
		id      string
		reqFact string
		expr    string
	}{
		{"EXPLICIT_FALSE", "paintedwolf.workers_idle", "paintedwolf.workers_idle == false"},
		{"EXPLICIT_ZERO", "paintedwolf.progress_open_items", "paintedwolf.progress_open_items == 0"},
		{"EXPLICIT_EMPTY", "paintedwolf.batch_phase", `paintedwolf.batch_phase == ""`},
	} {
		res, err := compileRule(tc.id, tc.reqFact, tc.expr).EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcZero)
		testutil.FailErr(t, tc.id, err)
		if res.Decision == nil || res.Decision.Rule != tc.id {
			t.Fatalf("%s: fixture overwrote explicit authoritative zero value; decision=%+v", tc.id, res.Decision)
		}
	}

	// 2. Absent optional facts (!Present) remain absent without fixture input,
	// accept typed fixture input under the fixture source when absent, and are
	// protected once the real producer publishes them.
	gcAbsent := NewGuardContext()
	gcAbsent.Anchor = AnchorToolPreInvoke
	actAbsent, err := activationWithDeclaration(gcAbsent, decl)
	testutil.FailErr(t, "absent activation", err)
	if _, present := actAbsent["paintedwolf.command_form"]; present {
		t.Fatal("command_form must be absent when producer leaves it unset")
	}
	if _, present := actAbsent["paintedwolf.mode_denied"]; present {
		t.Fatal("mode_denied must be absent when producer leaves it unset")
	}

	gcAbsentWithFixture := NewGuardContext()
	gcAbsentWithFixture.Anchor = AnchorToolPreInvoke
	gcAbsentWithFixture.FromScenario = true
	gcAbsentWithFixture.fixtureInputs = map[string]any{
		"paintedwolf.command_form": "read_file",
	}
	pubAbsent, _, err := publishOccurrence(gcAbsentWithFixture, decl)
	testutil.FailErr(t, "publishOccurrence absent with fixture", err)
	if got := pubAbsent.writtenBy["paintedwolf.command_form"]; got != "oar.conformance.fixture" {
		t.Fatalf("fixture source = %q, want oar.conformance.fixture (must not impersonate runtime source)", got)
	}
	resAbsent, err := compileRule("ABSENT_FILLED", "paintedwolf.command_form", `paintedwolf.command_form == "read_file"`).EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcAbsentWithFixture)
	testutil.FailErr(t, "absent filled by fixture", err)
	if resAbsent.Decision == nil || resAbsent.Decision.Rule != "ABSENT_FILLED" {
		t.Fatalf("absent optional fact should accept valid fixture input, got %+v", resAbsent.Decision)
	}

	gcPresentWithFixture := NewGuardContext()
	gcPresentWithFixture.Anchor = AnchorToolPreInvoke
	gcPresentWithFixture.FromScenario = true
	gcPresentWithFixture.Invocation.NativeOperation = "survey_repo"
	gcPresentWithFixture.fixtureInputs = map[string]any{
		"paintedwolf.command_form": "spoofed_form",
	}
	resPresent, err := compileRule("PRESENT_PROTECTED", "paintedwolf.command_form", `paintedwolf.command_form == "repo-map"`).EvaluateBlock(context.Background(), AnchorToolPreInvoke, gcPresentWithFixture)
	testutil.FailErr(t, "present protected from fixture", err)
	if resPresent.Decision == nil || resPresent.Decision.Rule != "PRESENT_PROTECTED" {
		t.Fatalf("present authoritative optional fact must not be overwritten by fixture, got %+v", resPresent.Decision)
	}
}
