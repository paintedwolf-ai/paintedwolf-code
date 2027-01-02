package promptrender

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// The full sweep owns every state. This test refuses each effect to one
// recipient for each combination of the effects its command holds, posture,
// surface, and mode.
func TestCommandEffectRefusalsNameTheEffect(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "load stock", err)
	coordinators, err := hoststate.CoordinatorStates(ctx)
	contractcheck.FailErr(t, "load coordinator states", err)
	workers, err := hoststate.WorkerStates(ctx)
	contractcheck.FailErr(t, "load worker states", err)
	all, err := buildOARAuthorityCells(ctx, stock, coordinators, workers)
	contractcheck.FailErr(t, "build authority cells", err)
	h, err := oarproducers.NewHarness(stock.Catalog, stock.Schemas, stock.Engine())
	contractcheck.FailErr(t, "build harness", err)
	seen := map[string]bool{}
	var cells []oarproducers.AuthCell
	for _, cell := range all {
		key := fmt.Sprint(cell.Role, cell.Mode, cell.Posture, cell.SurfaceID, cell.ProfileID, cell.Reach.Status("command"))
		for _, mark := range []string{toolcontract.ReachCommandMutation, toolcontract.ReachCommandExternalExec, toolcontract.ReachCommandNetworkEgress} {
			key += fmt.Sprint("/", cell.Auth.Reader.Held()[mark])
		}
		if !seen[key] {
			seen[key] = true
			cells = append(cells, cell)
		}
	}
	var summary CartesianSummary
	contractcheck.FailErr(t, "refuse command effects", runCommandEffectRefusals(ctx, stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}

// Invariant (a): no shipped policy template tests a closed-vocabulary fact
// (such as paintedwolf.session_mode or paintedwolf.refusal_cause) for bare presence.
func TestPolicyTemplatesNeverTestClosedListFactsForPresence(t *testing.T) {
	policyDir := filepath.Join("..", "..", "..", "..", "config", "packs", "painted-wolf", "platform", "policy")
	entries, err := os.ReadDir(policyDir)
	contractcheck.FailErr(t, "read policy dir", err)
	closedFacts := []string{"paintedwolf.session_mode", "paintedwolf.refusal_cause"}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(policyDir, entry.Name()))
		contractcheck.FailErr(t, "read policy "+entry.Name(), rErr)
		src := string(raw)
		for _, fact := range closedFacts {
			re := regexp.MustCompile(`\{%\s*if\s+(?:not\s+)?` + regexp.QuoteMeta(fact) + `\s*%\}`)
			if loc := re.FindString(src); loc != "" {
				t.Errorf("%s tests closed-list fact %s for bare presence: %s", entry.Name(), fact, loc)
			}
		}
	}
}

// Decision 047 point 3: when a query hits a folder table on the wrong database,
// the refusal dynamically names this session's visible folder databases as the
// prompt spells them (e.g. "$db/<folder>.db").
func TestFolderTableDatabaseRefusalNamesSessionDatabases(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "load stock", err)
	coordinators, err := hoststate.CoordinatorStates(ctx)
	contractcheck.FailErr(t, "load coordinator states", err)
	workers, err := hoststate.WorkerStates(ctx)
	contractcheck.FailErr(t, "load worker states", err)
	all, err := buildOARAuthorityCells(ctx, stock, coordinators, workers)
	contractcheck.FailErr(t, "build authority cells", err)
	h, err := oarproducers.NewHarness(stock.Catalog, stock.Schemas, stock.Engine())
	contractcheck.FailErr(t, "build harness", err)

	var cell oarproducers.AuthCell
	found := false
	for _, c := range all {
		if c.Role == "worker" && c.Reach.AcceptsField("command", "command") && c.Reach.ProgramMode("sqlite3", "query") {
			cell = c
			found = true
			break
		}
	}
	if !found {
		t.Fatal("no worker cell with sqlite3 query reach found")
	}
	reject := &toolrejection.ToolReject{
		Code: policycode.CommandDatabaseStopped,
		Data: map[string]any{
			"command":                  "sqlite3",
			"database_reason":          "unknown_object",
			"database_missing_table":   "`source_files`",
			"database_table_in_folder": true,
		},
		DatabaseRecovery: func(context.Context, string, string) (toolrejection.DatabaseRecovery, bool) {
			return toolrejection.DatabaseRecovery{
				Visible: []string{`"$db/coropa.db"`, `"$db/shared.db"`},
			}, true
		},
	}
	obs := h.ObserveRejectedTool(ctx, cell, "command", nil, reject)
	if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Body == "" {
		t.Fatalf("refusal lost text: %+v", obs)
	}
	for _, want := range []string{`"$db/coropa.db"`, `"$db/shared.db"`} {
		if !strings.Contains(obs.Body, want) {
			t.Fatalf("folder-table refusal did not name session folder database %s:\n%s", want, obs.Body)
		}
	}
}

func TestStepRefusalUsesTrueWorkflowPhaseAndLaterSteps(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "load stock", err)
	coordinators, err := hoststate.CoordinatorStates(ctx)
	contractcheck.FailErr(t, "load coordinator states", err)
	workers, err := hoststate.WorkerStates(ctx)
	contractcheck.FailErr(t, "load worker states", err)
	all, err := buildOARAuthorityCells(ctx, stock, coordinators, workers)
	contractcheck.FailErr(t, "build authority cells", err)
	h, err := oarproducers.NewHarness(stock.Catalog, stock.Schemas, stock.Engine())
	contractcheck.FailErr(t, "build harness", err)
	ops, err := loadSampleCommandOps()
	contractcheck.FailErr(t, "load sample ops", err)
	baseProfiles, err := sandbox.LoadToolProfilesWithCatalog(stock.Catalog)
	contractcheck.FailErr(t, "load base profiles", err)
	defs := make([]toolcontract.OperationDefinition, 0, len(ops))
	opByClass := map[toolcontract.CommandEffectClass]sampleCommandOp{}
	for _, op := range ops {
		defs = append(defs, op.def)
		opByClass[op.class] = op
	}
	findCell := func(t *testing.T, surfaceID string, mode api.SessionMode) oarproducers.AuthCell {
		t.Helper()
		for _, posture := range []api.SessionPosture{api.SessionPostureOrchestrate, api.SessionPostureBuild} {
			for _, c := range all {
				if c.Role == "coordinator" && c.Mode == mode && c.Posture == posture && c.SurfaceID == surfaceID {
					return c
				}
			}
		}
		if mode == api.SessionModeAsk {
			for _, posture := range []api.SessionPosture{api.SessionPostureOrchestrate, api.SessionPostureBuild} {
				for _, c := range all {
					if c.Role == "coordinator" && c.Mode == api.SessionModeAgent && c.Posture == posture && c.SurfaceID == surfaceID {
						c.Mode = api.SessionModeAsk
						c.Label += "/ask"
						return c
					}
				}
			}
		}
		t.Fatalf("no coordinator cell for surface=%s mode=%s in orchestrate/build posture", surfaceID, mode)
		return oarproducers.AuthCell{}
	}

	reconPath := filepath.Join("..", "..", "..", "..", "config", "packs", "painted-wolf", "recon-pack", "workflows", "recon-pack", "workflow.yaml")
	reconRaw, err := os.ReadFile(reconPath)
	contractcheck.FailErr(t, "read recon-pack workflow", err)
	reconManifest, err := workflowdef.ParseManifestYAML(reconRaw)
	contractcheck.FailErr(t, "parse recon-pack workflow", err)

	mixedManifest := workflowdef.Manifest{
		ID:     "mixed-build",
		Phases: []string{"plan", "draft", "work", "wrap", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "plan", CoordinatorSurface: "orchestrate_plan", Next: "draft"},
			{ID: "draft", CoordinatorSurface: "plan_research", Next: "work"},
			{ID: "work", CoordinatorSurface: "implement_investigate", Next: "wrap"},
			{ID: "wrap", CoordinatorSurface: "implement_synthesis", Next: "done"},
			{ID: "done", Terminal: true},
		},
	}
	lastNonReportManifest := workflowdef.Manifest{
		ID:     "mixed-survey-last",
		Phases: []string{"work", "verify", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", CoordinatorSurface: "implement_investigate", Next: "verify"},
			{ID: "verify", CoordinatorSurface: "survey_execute", Next: "done"},
			{ID: "done", Terminal: true},
		},
	}

	cases := []struct {
		name           string
		manifest       *workflowdef.Manifest
		phase          string
		surfaceID      string
		mode           api.SessionMode
		class          toolcontract.CommandEffectClass
		checkTerminal  bool
		wantLaterClaim bool
	}{
		// Real stock recon-pack: mixed surfaces, none allow mutation or external_exec.
		{name: "recon-pack first step plan", manifest: &reconManifest, phase: "plan", surfaceID: "orchestrate_plan", mode: api.SessionModeAgent, class: toolcontract.CommandMutation, checkTerminal: true, wantLaterClaim: false},
		{name: "recon-pack middle step reconcile", manifest: &reconManifest, phase: "reconcile", surfaceID: "recon_reconcile", mode: api.SessionModeAgent, class: toolcontract.CommandMutation, checkTerminal: true, wantLaterClaim: false},
		{name: "recon-pack last step report", manifest: &reconManifest, phase: "report", surfaceID: "implement_synthesis", mode: api.SessionModeAgent, class: toolcontract.CommandMutation, checkTerminal: true, wantLaterClaim: false},
		// Mixed-surface workflow where later steps allow mutation and external_exec.
		{name: "mixed workflow first step plan allows mutation later", manifest: &mixedManifest, phase: "plan", surfaceID: "orchestrate_plan", mode: api.SessionModeAgent, class: toolcontract.CommandMutation, checkTerminal: true, wantLaterClaim: true},
		{name: "mixed workflow first step plan in Ask mode allows nothing later", manifest: &mixedManifest, phase: "plan", surfaceID: "orchestrate_plan", mode: api.SessionModeAsk, class: toolcontract.CommandMutation, checkTerminal: true, wantLaterClaim: false},
		{name: "mixed workflow middle step draft allows external_exec later", manifest: &mixedManifest, phase: "draft", surfaceID: "plan_research", mode: api.SessionModeAgent, class: toolcontract.CommandExternalExec, checkTerminal: true, wantLaterClaim: true},
		{name: "mixed workflow last step wrap allows nothing later", manifest: &mixedManifest, phase: "wrap", surfaceID: "implement_synthesis", mode: api.SessionModeAgent, class: toolcontract.CommandMutation, checkTerminal: true, wantLaterClaim: false},
		{name: "mixed workflow last non-report step verify allows nothing later", manifest: &lastNonReportManifest, phase: "verify", surfaceID: "survey_execute", mode: api.SessionModeAgent, class: toolcontract.CommandMutation, checkTerminal: true, wantLaterClaim: false},
		// Chat without a workflow: omit step name and never claim a later step.
		{name: "chat without workflow on orchestrate_plan", manifest: nil, phase: "", surfaceID: "orchestrate_plan", mode: api.SessionModeAgent, class: toolcontract.CommandMutation, checkTerminal: true, wantLaterClaim: false},
		{name: "chat without workflow on implement_synthesis", manifest: nil, phase: "", surfaceID: "implement_synthesis", mode: api.SessionModeAgent, class: toolcontract.CommandMutation, checkTerminal: true, wantLaterClaim: false},
	}

	checkBody := func(t *testing.T, label, surfaceID, phase string, wantLater bool, body string) {
		t.Helper()
		if strings.Contains(body, surfaceID) {
			t.Errorf("%s: refusal leaked surface ID %q:\n%s", label, surfaceID, body)
		}
		if phase != "" {
			if !strings.Contains(body, fmt.Sprintf("step **%s**", phase)) {
				t.Errorf("%s: refusal missing phase name %q:\n%s", label, phase, body)
			}
		} else {
			if !strings.Contains(strings.ToLower(body), "this step") {
				t.Errorf("%s: no-workflow refusal missing \"this step\":\n%s", label, body)
			}
		}
		hasLater := strings.Contains(body, "a later step of this workflow") || strings.Contains(body, "A later step of this workflow")
		if hasLater != wantLater {
			t.Errorf("%s: later-step claim = %v, want %v:\n%s", label, hasLater, wantLater, body)
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cell := findCell(t, tc.surfaceID, tc.mode)
			exec, err := realExecutorForCell(baseProfiles, cell)
			contractcheck.FailErr(t, "build executor", err)
			var laterSurfaces []string
			if tc.manifest != nil {
				laterSurfaces = workflowdef.LaterPhaseSurfaces(*tc.manifest, tc.phase, tc.manifest.ID)
			}
			surf, err := exec.Metadata.FreezeProgramSurface(ctx, platform.ToolFilter{
				ProfileID:          cell.ProfileID,
				SurfaceID:          cell.SurfaceID,
				WorkflowPhase:      tc.phase,
				LaterPhaseSurfaces: laterSurfaces,
			}, defs)
			contractcheck.FailErr(t, "freeze surface", err)
			reject := toolrejection.AsToolReject(surf.ValidateOperation(opByClass[tc.class].bound))
			if reject == nil || reject.Code != policycode.CommandEffectNotAllowed {
				t.Fatalf("command want COMMAND_EFFECT_NOT_ALLOWED, got %+v", reject)
			}
			obs := h.ObserveRejectedTool(ctx, cell, "command", nil, reject)
			if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Body == "" {
				t.Fatalf("command refusal lost text: %+v", obs)
			}
			checkBody(t, "command", tc.surfaceID, tc.phase, tc.wantLaterClaim, obs.Body)

			if tc.checkTerminal {
				toolCtx := tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: "term-step-sess"},
					Turn: tools.InvocationTurn{
						TurnSurfaceID:      cell.SurfaceID,
						WorkflowPhase:      tc.phase,
						LaterPhaseSurfaces: laterSurfaces,
					},
					Source: tools.InvocationSource{AskMode: tc.mode == api.SessionModeAsk},
				}
				termRej, termErr := exec.Metadata.AdmitTerminalProgram(ctx, "terminal_open", cell.ProfileID, toolCtx)
				contractcheck.FailErr(t, "admit terminal", termErr)
				if termRej == nil || termRej.Code != policycode.CommandEffectNotAllowed {
					t.Fatalf("terminal_open want COMMAND_EFFECT_NOT_ALLOWED, got %+v", termRej)
				}
				termObs := h.ObserveRejectedTool(ctx, cell, "terminal_open", nil, termRej)
				if termObs.Kind != oarproducers.RefusalDeliveryPolicyRule || termObs.Body == "" {
					t.Fatalf("terminal_open refusal lost text: %+v", termObs)
				}
				checkBody(t, "terminal_open", tc.surfaceID, tc.phase, tc.wantLaterClaim, termObs.Body)
			}
		})
	}
}
