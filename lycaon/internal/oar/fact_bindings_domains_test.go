package oar

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHostBindingsCoverEveryDeclaredFactExceptExternalToolProperties(t *testing.T) {
	decl := InstalledEngineDeclaration()
	if decl == nil {
		t.Fatal("InstalledEngineDeclaration returned nil")
	}
	env, err := decl.Environment()
	testutil.FailErr(t, "Environment", err)

	bindings, err := HostBindings(decl)
	testutil.FailErr(t, "HostBindings", err)

	boundCount := 0
	externalCount := 0
	for name, factDecl := range env.Facts {
		regs := bindings.FactBindings(name)
		if IsExternalToolPropertyFact(name) {
			externalCount++
			if len(regs) != 0 {
				t.Errorf("external tool-property fact %s must not be duplicated in host bindings, got %d", name, len(regs))
			}
			continue
		}
		if len(regs) == 0 {
			t.Errorf("declared fact %s (%s) has no host binding", name, factDecl.Type)
			continue
		}
		boundCount++
		for _, reg := range regs {
			if reg.FactType != factDecl.Type {
				t.Errorf("fact %s binding type = %s, want %s", name, reg.FactType, factDecl.Type)
			}
		}
	}
	if boundCount == 0 || externalCount != 7 {
		t.Fatalf("bound=%d external=%d, want bound>0 and external=7", boundCount, externalCount)
	}
	for name := range env.Functions {
		if len(bindings.FunctionBindings(name)) == 0 {
			t.Errorf("declared function %s has no host binding", name)
		}
	}

	// Verify HostBindingsWithDomains accepts an external DomainBindingProvider cleanly
	// and rejects duplicates.
	toolProvider := func(_ *EngineDeclaration, e *oarcore.Environment) ([]BindingRegistration, error) {
		var out []BindingRegistration
		for name := range toolPropertyFacts {
			f, ok := e.Facts[name]
			if !ok {
				continue
			}
			out = append(out, BindingRegistration{
				Kind:          BindingKindFact,
				Name:          name,
				FactType:      f.Type,
				Source:        FactSource{Symbol: "github.com/lycaon/lycaon/internal/toolcontract.InvocationClassesOf", Kind: SourceCatalogProperty},
				Applicability: FactApplicability{AllApplicableAnchors: true},
				Capture:       CaptureOccurrence,
				Absence:       AbsenceZeroDefault,
				Authority:     AuthorityAuthoritative,
			})
		}
		return out, nil
	}
	combined, err := HostBindingsWithDomains(decl, toolProvider)
	testutil.FailErr(t, "HostBindingsWithDomains", err)
	for name := range toolPropertyFacts {
		if len(combined.FactBindings(name)) != 1 {
			t.Errorf("combined bindings for %s = %d, want 1", name, len(combined.FactBindings(name)))
		}
	}
	if _, err := HostBindingsWithDomains(decl, toolProvider, toolProvider); err == nil {
		t.Fatal("duplicate external domain provider must fail assembly")
	}

	// Verify omitting any required fact fails assembly.
	regs, err := buildHostBindingRegistrations(decl, env)
	testutil.FailErr(t, "buildHostBindingRegistrations", err)
	omitted := make([]BindingRegistration, 0, len(regs)-1)
	for _, r := range regs {
		if r.Name == "paintedwolf.batch_phase" {
			continue
		}
		omitted = append(omitted, r)
	}
	if _, err := assembleHostBindings(decl, env, omitted); err == nil {
		t.Fatal("omitting paintedwolf.batch_phase binding must fail assembly")
	}
}

func TestTypedDomainProjectionSameTypeSourceSwapAndCompiledRules(t *testing.T) {
	decl := InstalledEngineDeclaration()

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
		credentialLen      int64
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
			credentialLen:      12,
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
			credentialLen:      24,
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

	ruleYAML := []byte(`oar: "1.0"
id: DOMAIN_BINDING_VERIFY
on: tool.pre_invoke
kind: policy
effect: block
when: >-
  tool == "command"
  && paintedwolf.operation == "survey_repo"
  && paintedwolf.batch_phase == "dispatch"
  && paintedwolf.scope_mode == "write"
  && paintedwolf.network_mode == "isolated"
  && paintedwolf.progress_open_items == 3
  && paintedwolf.synthesis_delay_count == 1
  && paintedwolf.active_worker_count == 2
  && paintedwolf.settled_processes == 4
  && paintedwolf.reproduced_source_lines == 19
  && paintedwolf.credential_length == 12
  && !paintedwolf.workers_idle
  && paintedwolf.worker_spawn_blocked
  && paintedwolf.confine_applied
  && mcp_server_id == "srv-alpha"
  && mcp_tool_name == "tool-alpha"
  && mcp_call_ok
copy:
  reason: "phase={{ paintedwolf.batch_phase }} op={{ paintedwolf.operation }} mcp={{ mcp_server_id }}"
`)
	loader, err := NewLoader("")
	testutil.FailErr(t, "NewLoader", err)
	rule, err := loader.CompileYAML(ruleYAML)
	testutil.FailErr(t, "CompileYAML", err)
	pipe := NewGuardPipeline(NewRuleSet([]*Rule{rule}), loader, NewCounterStore())
	pipe.EnableAnchor(AnchorToolPreInvoke)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gc := NewGuardContext()
			gc.Anchor = AnchorToolPreInvoke
			gc.Session.SessionID = "sess-" + tc.name
			gc.Session.Role = SessionRoleCoordinator
			gc.Invocation.Tool = tc.tool
			gc.Invocation.NativeOperation = tc.nativeOp
			gc.Workflow.BatchPhase = tc.batchPhase
			gc.Workers.ScopeMode = tc.scopeMode
			gc.Execution.NetworkMode = tc.networkMode
			gc.Progress.ProgressOpenItems = tc.progressOpen
			gc.Workflow.SynthesisDelayCount = tc.synthesisDelay
			gc.Workers.ActiveWorkerCount = tc.activeWorkers
			gc.Execution.SettledProcesses = tc.settledProcs
			gc.Source.ReproducedSourceLines = tc.reproducedLines
			gc.Credential.CredentialLength = tc.credentialLen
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

			// Independent expectations for sibling same-type fields.
			if act["paintedwolf.progress_open_items"] != tc.progressOpen {
				t.Fatalf("progress_open_items = %v, want %d", act["paintedwolf.progress_open_items"], tc.progressOpen)
			}
			if act["paintedwolf.synthesis_delay_count"] != tc.synthesisDelay {
				t.Fatalf("synthesis_delay_count = %v, want %d", act["paintedwolf.synthesis_delay_count"], tc.synthesisDelay)
			}
			if act["paintedwolf.active_worker_count"] != tc.activeWorkers {
				t.Fatalf("active_worker_count = %v, want %d", act["paintedwolf.active_worker_count"], tc.activeWorkers)
			}
			if act["paintedwolf.settled_processes"] != tc.settledProcs {
				t.Fatalf("settled_processes = %v, want %d", act["paintedwolf.settled_processes"], tc.settledProcs)
			}
			if act["paintedwolf.progress_has_one_open_item"] != (tc.progressOpen == 1) {
				t.Fatalf("progress_has_one_open_item = %v, want %v", act["paintedwolf.progress_has_one_open_item"], tc.progressOpen == 1)
			}
			if act["paintedwolf.receiving_tool_summarize"] != (tc.tool == "summarize") {
				t.Fatalf("receiving_tool_summarize = %v, want %v", act["paintedwolf.receiving_tool_summarize"], tc.tool == "summarize")
			}

			res, err := pipe.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gc)
			testutil.FailErr(t, "EvaluateBlock", err)
			fired := res.Decision != nil && res.Decision.Effect == oarcore.EffectBlock
			if fired != tc.wantFire {
				t.Fatalf("fired = %v, want %v (trace=%+v)", fired, tc.wantFire, res.Trace)
			}
			if tc.wantFire {
				wantCopy := "phase=dispatch op=survey_repo mcp=srv-alpha"
				if res.Decision.Copy.Reason != wantCopy {
					t.Fatalf("copy.reason = %q, want %q", res.Decision.Copy.Reason, wantCopy)
				}
			}
		})
	}
}

func TestAuthorityPrecedenceBlocksRawPublishedAndDiagnosticSpoofing(t *testing.T) {
	decl := InstalledEngineDeclaration()
	gc := NewGuardContext()
	gc.Anchor = AnchorToolRejected
	gc.Session.Role = SessionRoleWorker
	gc.Session.PermissionProfile = "worker_ro"
	gc.ObservedRejectCode = "REAL_CODE"
	gc.Workflow.BatchPhase = batch.PhaseSynthesize
	gc.Counters.FireCount = 5
	gc.Refusals.RefusedSocketPaths = []string{"/tmp/real.sock"}

	// Attempt to spoof via raw gc.Published (must be ignored on production occurrences).
	gc.Published["paintedwolf.batch_phase"] = "spoofed_published"
	gc.Published["paintedwolf.rejection_code"] = "SPOOFED_CODE"
	gc.Published["fire_count"] = int64(999)
	gc.Published["paintedwolf.freeform_invented"] = "should_not_appear"

	// Attempt to spoof via gc.ObservationData (diagnostic authority cannot override
	// authoritative domain writes or engine identity, and cannot invent undeclared facts).
	gc.ObservationData = map[string]any{
		"rejection_code":        "DIAG_SPOOFED_CODE",
		"profile":               "diag_spoofed_profile",
		"batch_phase":           "diag_spoofed_phase",
		"socket_url_references": "diag_spoofed_socket",
		"reason":                "bare_repo_scope",
		"undeclared_extra_key":  "opaque_detail",
	}

	act, err := activationWithDeclaration(gc, decl)
	testutil.FailErr(t, "activationWithDeclaration", err)

	if act["paintedwolf.batch_phase"] != batch.PhaseSynthesize {
		t.Fatalf("batch_phase = %v, want %q", act["paintedwolf.batch_phase"], batch.PhaseSynthesize)
	}
	if act["paintedwolf.rejection_code"] != "REAL_CODE" {
		t.Fatalf("rejection_code = %v, want REAL_CODE", act["paintedwolf.rejection_code"])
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
	rule, err := loader.CompileYAML([]byte(`oar: "1.0"
id: LAZY_RECOVERY_CHECK
on: tool.pre_invoke
kind: policy
effect: warn
when: paintedwolf.task_callable && fire_count == 0
on_fire:
  - increment_counter
copy:
  reason: "task callable"
`))
	testutil.FailErr(t, "CompileYAML", err)
	pipe := NewGuardPipeline(NewRuleSet([]*Rule{rule}), loader, NewCounterStore())
	pipe.EnableAnchor(AnchorToolPreInvoke)

	gcA := NewGuardContext()
	gcA.Session.SessionID = "sess-a"
	gcA.RegisterProvider("paintedwolf.task_callable", func(target *GuardContext) error {
		target.PublishLazyObservation(RecoveryToolsSourceSymbol, "paintedwolf.task_callable", true)
		return nil
	})
	gcB := NewGuardContext()
	gcB.Session.SessionID = "sess-b"
	gcB.RegisterProvider("paintedwolf.task_callable", func(target *GuardContext) error {
		target.PublishLazyObservation(RecoveryToolsSourceSymbol, "paintedwolf.task_callable", false)
		return nil
	})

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

	// Verify wrong source symbol on lazy observation is rejected.
	gcBad := NewGuardContext()
	gcBad.Anchor = AnchorToolPreInvoke
	gcBad.PublishLazyObservation(SessionSourceSymbol, "paintedwolf.task_callable", true)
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
	// Verify detector fact set matches oarcore content-safety profile SSOT.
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
