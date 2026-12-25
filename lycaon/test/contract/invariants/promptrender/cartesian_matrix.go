package promptrender

import (
	"context"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/interactions"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// CartesianSummary aggregates reach/claim violations, render cache statistics,
// skill audit metrics, and branch/cell coverage across every recipient host state.
type CartesianSummary struct {
	DatabaseCells, DatabaseReuses int
	databaseProjections           map[databaseProjection]bool
	databasePython                map[databaseProjection]databasePython
	// PythonCells counts eligible cells independently of the program map,
	// which counts the cells teaching each distinct program.
	PythonCells    int
	PythonPrograms map[PythonProgram]int
	// TemporaryStorageClaims counts the cells rendering each distinct
	// temporary-storage claim.
	TemporaryStorageClaims map[TemporaryStorageClaim]int
	// DatabaseRedirectCells and DatabaseRedirectNoCalls count every database
	// redirect cell rendered across the matrix; DatabaseRedirectCalls and
	// DatabaseRedirectSpecs map every delivered call + frozen authority/binding/
	// destination state to its cell count and actual TurnAuthority so every
	// delivered call executes under its own frozen rights.
	DatabaseRedirectCells   int
	DatabaseRedirectNoCalls int
	DatabaseRedirectCalls   map[DatabaseRedirectExecution]int
	DatabaseRedirectSpecs   map[DatabaseRedirectExecution]DatabaseRedirectSpec
	// Accumulated across parallel sweeps; merged by mergeAccumulated.
	Violations                     []string
	PythonRoutingViolations        []string
	CoordinatingReadOnlyViolations []string
	CoordinatorPromptCount         int
	CoordinatorProcCount           int
	WorkerArtifactCount            int
	KickAndNudgeCount              int
	InjectAndGuidanceCount         int
	ToolDescriptionCount           int
	OARRuleEvalCount               int

	// Owned by a single sweep or the top-level run, not accumulated across sweeps.
	FolderlessParkVerified bool
	// PlainPersonas holds the worker persona renders without host resources.
	PlainPersonas KickFamily
	SkillAudit    SkillSurfaceAudit
	// SkillTexts and SkillClaims are the skill audit's renders as texts and
	// their claim results. The renders carry the recipient authorities,
	// which the summary outlives, so SkillAudit keeps none.
	SkillTexts  []SkillText
	SkillClaims KickFamily
	Coverage    hoststate.CoverageReport
	Conditions  []hoststate.ObservedCondition
	// Kicks holds each kick family's renders and violations.
	Kicks       map[string]*KickFamily
	CacheHits   int
	CacheMisses int
	// setCase names the case the following renders belong to.
	setCase func(string)
}

// mergeAccumulated folds every field accumulated by a sweep into sum.
func (sum *CartesianSummary) mergeAccumulated(part *CartesianSummary) {
	sum.Violations = append(sum.Violations, part.Violations...)
	sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, part.PythonRoutingViolations...)
	sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, part.CoordinatingReadOnlyViolations...)
	sum.CoordinatorPromptCount += part.CoordinatorPromptCount
	sum.CoordinatorProcCount += part.CoordinatorProcCount
	sum.WorkerArtifactCount += part.WorkerArtifactCount
	sum.KickAndNudgeCount += part.KickAndNudgeCount
	sum.InjectAndGuidanceCount += part.InjectAndGuidanceCount
	sum.DatabaseCells += part.DatabaseCells
	sum.DatabaseReuses += part.DatabaseReuses
	sum.addPython(databasePython{part.PythonCells, part.PythonPrograms})
	for claim, n := range part.TemporaryStorageClaims {
		sum.addTemporaryStorageClaim(claim, n)
	}
	sum.DatabaseRedirectCells += part.DatabaseRedirectCells
	sum.DatabaseRedirectNoCalls += part.DatabaseRedirectNoCalls
	for exec, n := range part.DatabaseRedirectCalls {
		sum.addDatabaseRedirectCall(exec, part.DatabaseRedirectSpecs[exec], n)
	}
	sum.ToolDescriptionCount += part.ToolDescriptionCount
	sum.OARRuleEvalCount += part.OARRuleEvalCount
}

// KickFamily is one render family's sweep result in the host-state matrix.
type KickFamily struct {
	Rendered   int
	Violations []string
}

const (
	kickFamilyCoordinator = "coordinator"
	kickFamilyWorker      = "worker"
	kickFamilyPhase       = "phase"
)

var cartesianInvariants = []invariants.Invariant{
	{
		Name: "host-state-matrix-names-only-offered",
		Anchors: []invariants.Anchor{
			personaRenderer,
			kickRenderer,
			invariants.Func("internal/coordinator/inject", "RenderToolProceduresBlock"),
		},
		Check: checkHostStateMatrix,
	},
	{
		Name: "python-routing-follows-projected-authority",
		Anchors: []invariants.Anchor{
			invariants.Func("internal/toolfeedback", "publishPythonOARFacts"),
		},
		Check: func(r *invariants.Run) {
			for _, v := range cartesianSummary(r).PythonRoutingViolations {
				r.Report("%s", v)
			}
		},
	},
	{
		Name: "stock-templates-and-oar-have-no-dead-or-vacuous-branches",
		Anchors: []invariants.Anchor{
			invariants.Decl("internal/pongoplain", "BranchRecorder"),
			invariants.Decl("internal/oar", "RuleBranchRecorder"),
		},
		Check: checkNoDeadOrVacuousBranches,
	},
	{
		Name: "stock-skills-delivered-under-stock-profiles",
		Anchors: []invariants.Anchor{
			invariants.Func("internal/toolvocab", "SkillToolsOfferedForReader"),
		},
		Check: checkStockSkillsDelivered,
	},
	{
		Name: "coordinating-read-only-never-names-mutations-or-false-return",
		Anchors: []invariants.Anchor{
			personaRenderer,
			kickRenderer,
			invariants.Func("internal/coordinator/surfacecatalog", "ExecutionMode"),
		},
		Check: checkCoordinatingReadOnlyInvariant,
	},
}

var (
	cachedBaseSpawnVars = sync.OnceValue(spawn.PolicyTemplateVars)

	cachedStockCartesianMatrix = sync.OnceValues(func() (*CartesianSummary, error) {
		ctx := context.Background()
		s, err := LoadStock(ctx)
		if err != nil {
			return nil, err
		}
		return runCartesianMatrixUncached(ctx, s)
	})
)

func (sum *CartesianSummary) markCase(id string) {
	if sum.setCase != nil {
		sum.setCase(id)
	}
}

func cloneBaseSpawnVars() map[string]any {
	return maps.Clone(cachedBaseSpawnVars())
}

func hasSiteOverlayFiles(site string) bool {
	if strings.TrimSpace(site) == "" {
		return false
	}
	entries, err := os.ReadDir(site)
	return err == nil && len(entries) > 0
}

func cartesianSummary(r *invariants.Run) *CartesianSummary {
	return invariants.Part(r.Corpus, "host-state matrix", func() (*CartesianSummary, error) {
		return RunCartesianMatrix(context.Background(), stock(r))
	})
}

func checkHostStateMatrix(r *invariants.Run) {
	sum := cartesianSummary(r)
	r.Expect(sum.CoordinatorPromptCount, "coordinator standing prompt renders")
	r.Expect(sum.CoordinatorProcCount, "coordinator tool procedure renders")
	r.Expect(sum.WorkerArtifactCount, "worker persona and inject renders")
	r.Expect(sum.SkillAudit.AdmittedChecks, "admitted skill checks")
	r.Expect(sum.SkillAudit.ExcludedChecks, "excluded skill checks")
	r.Expect(sum.KickAndNudgeCount, "kick and nudge renders")
	r.Expect(sum.InjectAndGuidanceCount, "inject and guidance renders")
	r.Expect(sum.ToolDescriptionCount, "projected tool description checks")
	r.Expect(sum.OARRuleEvalCount, "OAR next-steps rule evaluations")
	if !sum.FolderlessParkVerified {
		r.Report("0-root WorkflowWorkersInFlight -> implement_park cell was not verified")
	}
	for _, v := range sum.Violations {
		r.Report("%s", v)
	}
}

func checkNoDeadOrVacuousBranches(r *invariants.Run) {
	sum := cartesianSummary(r)
	r.Expect(len(sum.Coverage.DiscoveredTemplates), "discovered stock templates")
	r.Expect(len(sum.Coverage.DiscoveredRules), "discovered OAR next-steps rules")
	r.Expect(len(sum.Coverage.TemplateBranches), "discovered template branches")
	r.Expect(len(sum.Coverage.RuleBranches), "discovered OAR rule branches")
	if err := sum.Coverage.Validate(); err != nil {
		r.Report("%v", err)
	}
	missing, selected, err := missingSelectedTemplates(stock(r))
	r.Must(err)
	r.Expect(selected, "templates selected by surface, mode and run-state selectors")
	for _, ref := range missing {
		r.Report("selected template %s is not shipped", ref)
	}
}

func checkStockSkillsDelivered(r *invariants.Run) {
	audit := cartesianSummary(r).SkillAudit
	r.Expect(len(audit.AllStockSkillNames), "stock skills")
	r.Expect(len(audit.StockDeliveredSkills), "stock skills delivered under stock profiles")
	r.Expect(len(audit.StockImplementSkills), "stock skills delivered under stock implement profile")
	r.Expect(len(audit.DeferredCommandImplementSkills), "stock skills delivered under deferred-command implement profile")
	for _, name := range audit.AllStockSkillNames {
		if !audit.StockDeliveredSkills[name] {
			r.Report("stock skill %q was not delivered under any stock profile", name)
		}
	}
	for _, name := range sortedKeys(audit.StockImplementSkills) {
		if !audit.DeferredCommandImplementSkills[name] {
			r.Report("stock skill %q delivered under stock implement profile was hidden when command is deferred", name)
		}
	}
}

// RunCartesianMatrix executes the prompt, skill, inject, schema and OAR renders across
// hoststate.CoordinatorStates and hoststate.WorkerStates with branch tracking active.
func RunCartesianMatrix(ctx context.Context, s *Stock) (*CartesianSummary, error) {
	if !hasSiteOverlayFiles(s.Site) {
		return cachedStockCartesianMatrix()
	}
	return runCartesianMatrixUncached(ctx, s)
}

func runCartesianMatrixUncached(ctx context.Context, s *Stock) (*CartesianSummary, error) {
	defer holdRecipients()()
	tracker := hoststate.NewCoverageTracker()
	if err := registerStockTemplatesInTracker(s, tracker); err != nil {
		return nil, err
	}
	oarBundle, err := loadEffectiveOARNextStepsBundle(s)
	if err != nil {
		return nil, err
	}
	for _, rule := range oarBundle.nextStepRules {
		tracker.RegisterRule(rule)
	}
	registerExpectedZeroBranches(tracker)
	tracker.ObserveConditions(renderRecipient, occurrenceRecipient)

	restore := tracker.Install()
	defer restore()

	cache := hoststate.NewRenderCache()
	sum := &CartesianSummary{setCase: tracker.SetCase}

	coordStates, err := hoststate.CoordinatorStates(ctx)
	if err != nil {
		return nil, err
	}
	workerStates, err := hoststate.WorkerStates(ctx)
	if err != nil {
		return nil, err
	}
	for _, st := range coordStates {
		tracker.RecordCell(st.Excluded, st.ExcludedReason)
	}
	for _, ws := range workerStates {
		tracker.RecordCell(ws.Excluded, ws.ExcludedReason)
	}

	sum.markCase("kicks and injects")
	if err := runKicksAndInjectsMatrix(ctx, s, tracker, sum); err != nil {
		return nil, err
	}
	if err := runGuidanceCaseSweep(ctx, s, tracker, sum); err != nil {
		return nil, err
	}
	parts, err := runTemplateSweeps(ctx, tracker, []templateSweep{
		func(ctx context.Context, part *CartesianSummary) error {
			part.markCase("OAR producers")
			if err := runOARNextStepsMatrix(ctx, s, oarBundle, coordStates, workerStates, part); err != nil {
				return err
			}
			return checkWatchProjection(ctx, coordStates, part)
		},
		func(ctx context.Context, part *CartesianSummary) error {
			return runCoordinatorPromptAndProcedureMatrix(ctx, s, coordStates, cache, part)
		},
		func(ctx context.Context, part *CartesianSummary) error {
			return runWorkerPersonaAndInjectMatrix(ctx, s, cache, part)
		},
		func(ctx context.Context, part *CartesianSummary) error {
			return runSkillAuditMatrix(ctx, s, cache, part)
		},
	})
	if err != nil {
		return nil, err
	}
	for i := range parts {
		sum.mergeAccumulated(&parts[i])
	}
	sum.FolderlessParkVerified = parts[1].FolderlessParkVerified
	sum.PlainPersonas = parts[2].PlainPersonas
	sum.SkillAudit = parts[3].SkillAudit
	sum.SkillTexts = parts[3].SkillTexts
	sum.SkillClaims = parts[3].SkillClaims

	hits, misses, _ := cache.Stats()
	sum.CacheHits = hits
	sum.CacheMisses = misses
	sum.Coverage = tracker.Report()
	sum.Conditions = tracker.Conditions()
	return sum, nil
}

func runSkillAuditMatrix(ctx context.Context, s *Stock, cache *hoststate.RenderCache, sum *CartesianSummary) error {
	sum.markCase("skill audit")
	audit, err := AuditStockSkillSurfaces(ctx, s, cache)
	if err != nil {
		return err
	}
	sum.Violations = append(sum.Violations, audit.Violations...)
	checkSkillRenderClaims(s, audit.Renders, cache, sum)
	sum.SkillTexts = skillTexts(audit.Renders)
	audit.Renders = nil
	sum.SkillAudit = audit
	return nil
}

func registerStockTemplatesInTracker(s *Stock, tracker *hoststate.CoverageTracker) error {
	templates, err := interactions.TemplateUnits(s.Catalog)
	if err != nil {
		return err
	}
	for id, source := range templates {
		if err := tracker.RegisterTemplate(id, source, pongoplain.Composed); err != nil {
			return err
		}
	}
	tracker.AttributeTemplateRefs(func(ref string) (string, bool) {
		return interactions.TemplateIdentity(s.Catalog, templates, ref)
	})
	gateTmplBytes, err := config.Read(config.GateFeedbackTmplDir + "/_gate.md.tmpl")
	if err != nil {
		return err
	}
	if err := tracker.RegisterTemplate("guidance/gate-feedback-templates/_gate.md.tmpl", string(gateTmplBytes), pongoplain.Isolated); err != nil {
		return err
	}
	skillsList, err := StockSkills(s)
	if err != nil {
		return err
	}
	for _, sk := range skillsList {
		if sk.Project {
			continue
		}
		if err := tracker.RegisterTemplate("skills/"+sk.Name+"/SKILL.md", sk.Body, pongoplain.Isolated); err != nil {
			return err
		}
		for _, rel := range sk.MarkdownResources() {
			resBytes, rErr := sk.ReadResource(rel)
			if rErr != nil {
				return rErr
			}
			if err := tracker.RegisterTemplate("skills/"+sk.Name+"/"+rel, string(resBytes), pongoplain.Isolated); err != nil {
				return err
			}
		}
	}
	return nil
}

func registerExpectedZeroBranches(tracker *hoststate.CoverageTracker) {
	registerGuidanceExpectedZeroBranches(tracker)
	// Every shipped gate-feedback leaf declares unconditional missing_signals,
	// so the template's fallback branch is never taken by stock leaves.
	gateReason := "every shipped guidance/gate-feedback/*.yaml leaf declares unconditional missing_signals (when: \"true\"), keeping matched_signals non-empty in production"
	tracker.ExpectZeroTemplateBranch("guidance/gate-feedback-templates/_gate.md.tmpl@L5:C4:if", hoststate.ExpectedZeroFalse, gateReason)
	tracker.ExpectZeroTemplateBranch("guidance/gate-feedback-templates/_gate.md.tmpl@L11:C4:else", hoststate.ExpectedZeroTrue, gateReason)

	// coordinator-surfaces.yaml lists command and source_history only on
	// floors, and a coordinator reader's requestable tools are its surface's
	// loadable tools (prompts.NewReader projectReach), so neither is ever
	// requestable on a coordinator turn.
	coordinatorFloorOnly := "coordinator-surfaces.yaml never lists %s as loadable; prompts.NewReader makes only the surface's loadable tools requestable"
	tracker.ExpectZeroTemplateBranch("agents/prompts/coordinator-surface-ask@L3:C142:if", hoststate.ExpectedZeroFalse,
		fmt.Sprintf(coordinatorFloorOnly, "command"))
	tracker.ExpectZeroTemplateBranch("agents/prompts/coordinator-surface-ask@L3:C184:else", hoststate.ExpectedZeroTrue,
		fmt.Sprintf(coordinatorFloorOnly, "command"))
	tracker.ExpectZeroTemplateBranch("agents/prompts/coordinator-surface-ask@L3:C651:elif", hoststate.ExpectedZeroTrue,
		fmt.Sprintf(coordinatorFloorOnly, "source_history"))
	tracker.ExpectZeroTemplateBranch("guidance/source-changes@L7:C454:elif", hoststate.ExpectedZeroTrue,
		fmt.Sprintf(coordinatorFloorOnly, "source_history")+" (inject-source-changes.yaml selects surface: coordinator)")
	const coordinatorRecallFloor = "coordinator-surfaces.yaml lists recall on every stock coordinator surface floor and stock coordinator.yaml holds recall sticky"
	for _, id := range []string{
		"guidance/coordinator-citation-grounding@L26:C320:elif",
		"guidance/coordinator-leg-finished@L6:C4:elif",
		"shared/partials/coordinator-synthesis-wrapup@L35:C4:elif",
	} {
		tracker.ExpectZeroTemplateBranch(id, hoststate.ExpectedZeroFalse, coordinatorRecallFloor)
	}
	const composeCatalogFloor = "coordinator-surfaces.yaml lists workflow_catalog_summaries on workflow_compose's floor and stock coordinator.yaml holds it sticky"
	tracker.ExpectZeroTemplateBranch("agents/prompts/coordinator-mode-compose@L11:C218:elif", hoststate.ExpectedZeroFalse, composeCatalogFloor)
	tracker.ExpectZeroTemplateBranch("agents/prompts/coordinator-mode-compose@L11:C333:else", hoststate.ExpectedZeroTrue, composeCatalogFloor)
	tracker.ExpectZeroTemplateBranch("shared/partials/agent-tool-surface@L33:C4:if", hoststate.ExpectedZeroFalse,
		"prompts.fillWorkerReaderFacts sets reject_codes from recoverableRejectCodes over the host's shipped hint catalog, which is never empty")
	runnerReach := "native-tools.yaml: command and verify each accept capability_request.socket_paths, " +
		"and no runner tool reaches a turn without workspace roots (no_folder_allowlist omits them; internal/worker/task_tool.go WORKER_WORKSPACE_REQUIRED)"
	tracker.ExpectZeroTemplateBranch("shared/partials/capability-request-grammar@L1:C732:if", hoststate.ExpectedZeroFalse, runnerReach)
	tracker.ExpectZeroTemplateBranch("shared/partials/capability-request-grammar@L1:C320:if", hoststate.ExpectedZeroFalse,
		"this grammar is shown for stock workspace runners, whose schemas accept a write root")
	tracker.ExpectZeroTemplateBranch("shared/partials/coordinator-parallel-fanout-dispatch@L1:C418:if", hoststate.ExpectedZeroTrue,
		"the stock implement_dispatch surface renders coordinator-mode-implement-dispatch; coordinator-surfaces.yaml exposes preview_overlay on the promotion floor only")
	const stockLocalNetwork = "stock native process runners project local_listen and loopback_connect together"
	for _, id := range []string{
		"skills/build-and-test-mobile-apps/references/build_and_test_android.md@L3:C193:if",
		"skills/build-and-test-mobile-apps/references/build_and_test_android.md@L3:C307:if",
		"skills/inspect-a-database/references/inspect_a_redis_instance.md@L7:C272:if",
		"skills/emulate-aws-locally/SKILL.md@L3:C185:if",
		"skills/inspect-a-kafka-topic/SKILL.md@L3:C224:if",
		"skills/run-browser-e2e-tests/SKILL.md@L10:C358:if",
		"skills/run-browser-e2e-tests/SKILL.md@L10:C478:if",
		"skills/verify-visual-change/references/page-evidence.md@L10:C153:if",
		"skills/work-with-kubernetes/references/stand_up_a_local_cluster.md@L3:C232:if",
		"skills/work-with-supabase/SKILL.md@L3:C241:if",
	} {
		tracker.ExpectZeroTemplateBranch(id, hoststate.ExpectedZeroFalse, stockLocalNetwork)
	}
	effectFlags := "prompts/reader_facts.go sets the profile_command_* effect flags only when command is offered, and native-edit-tool renders these lines " +
		"and includes large-file-write-discipline only under profile_command_mutation"
	for _, id := range []string{"shared/units/native-edit-tool@L5:C305:if", "shared/partials/large-file-write-discipline@L1:C64:if",
		"shared/partials/large-file-write-discipline@L2:C4:if", "shared/partials/large-file-write-discipline@L2:C207:if"} {
		tracker.ExpectZeroTemplateBranch(id, hoststate.ExpectedZeroFalse, effectFlags)
	}
	commandRoots := "command reaches the project on no turn without workspace roots: coordinator-surfaces.yaml no_folder_allowlist narrows it to records, and internal/worker/task_tool.go refuses a rootless worker whose command reads the project (WORKER_WORKSPACE_REQUIRED)"
	tracker.ExpectZeroTemplateBranch("shared/partials/command-surface@L5:C4:if", hoststate.ExpectedZeroFalse, commandRoots)
	tracker.ExpectZeroTemplateBranch("skills/run-a-throwaway-service/SKILL.md@L10:C402:if", hoststate.ExpectedZeroFalse,
		"the stock recipients admit this host_resources skill with command offered and workspace roots; the shared process runner filter excludes a deferred-only command")
	tracker.ExpectZeroTemplateBranch("skills/diagnose-performance/references/diagnose_resource_exhaustion.md@L17:C440:if", hoststate.ExpectedZeroFalse, commandRoots)
	secretVarNaming := "stock secret_generate and ask_user schemas always declare the variable naming fields; can_name_secret_variable is false only when a custom overlay or build omits them"
	for _, id := range []string{
		"shared/units/managed-secret-tools@L3:C225:if",
		"shared/units/managed-secret-tools@L3:C1065:if",
	} {
		tracker.ExpectZeroTemplateBranch(id, hoststate.ExpectedZeroFalse, secretVarNaming)
	}

	// Each step.when below is computed from the same toolreach.Request
	// predicate Sequence verifies, so .reach == false cannot occur.
	tracker.ExpectZeroRuleBranch("PROCESS_UNSUPPORTED", "steps[0].reach", hoststate.ExpectedZeroFalse,
		"step.when size(paintedwolf.admitted_process_capability_fields) > 0 requires request.AcceptsField(\"command\", ...), which structurally implies Sequence(command) == true")
	tracker.ExpectZeroRuleBranch("TOOL_ACTION_IN_TEXT", "steps[0].reach", hoststate.ExpectedZeroFalse,
		"step.when size(paintedwolf.text_action_command_forms) > 0 requires gc.Reach.Status(\"command\") == Callable, which structurally implies Sequence(command) == true")
	const loaderReach = "toolreach.Request.Status treats a deferred tool as loadable only when request_tools can accept that tool in need; the production guard and the step use that same request"
	for _, rule := range []string{"CREDENTIAL_LITERAL", "WEAK_CREDENTIAL_LITERAL"} {
		tracker.ExpectZeroRuleBranch(rule, "steps[2].reach", hoststate.ExpectedZeroFalse,
			"ask_user_loadable_without_schema requires Status(ask_user) == Loadable; "+loaderReach)
	}
	tracker.ExpectZeroRuleBranch("SECRET_VARIABLE_UNSET", "steps[0].reach", hoststate.ExpectedZeroFalse,
		"step.when paintedwolf.ask_user_secret_allowed requires ask_user to be callable or loadable, which structurally implies Sequence(ask_user) == true")
	tracker.ExpectZeroRuleBranch("PROCESS_UNSUPPORTED", "steps[1].reach", hoststate.ExpectedZeroFalse,
		"command_loadable_without_schema requires Status(command) == Loadable; "+loaderReach)
	tracker.ExpectZeroRuleBranch("TOOL_ACTION_IN_TEXT", "steps[1].reach", hoststate.ExpectedZeroFalse,
		"text_action_loadable_tools contains only targets with Status == Loadable; "+loaderReach)
	tracker.ExpectZeroRuleBranch("TOOL_COMMAND_OPERATION", "steps[0].reach", hoststate.ExpectedZeroFalse,
		"step.when paintedwolf.command_operation_reachable requires ObserveCommandOperationReach() to verify command is Callable/Loadable with >=1 admitted program form, which structurally implies Sequence(command) == true")
	tracker.ExpectZeroRuleBranch(policycode.SandboxTerminalOperationRefused.String(), "steps[0].reach", hoststate.ExpectedZeroFalse,
		"command_external_reachable requires ProgramMode(external, dispatch), which requires command to be Callable or Loadable; the bare command step has no arguments that Sequence can reject")
	const dbDiscoveryReach = "BlockPlane sets database_discovery and database_relation only when gc.Reach.AcceptsField(\"command\", \"command\") && gc.Reach.ProgramMode(\"sqlite3\", \"query\"), and these steps only list tables or schemas, which any reader of the database may run"
	tracker.ExpectZeroRuleBranch(policycode.CommandDatabaseOperandProtected.String(), "steps[0].reach", hoststate.ExpectedZeroFalse, dbDiscoveryReach)
	tracker.ExpectZeroRuleBranch("COMMAND_DATABASE_STOPPED", "steps[0].reach", hoststate.ExpectedZeroFalse, dbDiscoveryReach)
	tracker.ExpectZeroRuleBranch("COMMAND_DATABASE_STOPPED", "steps[1].reach", hoststate.ExpectedZeroFalse, dbDiscoveryReach)
	tracker.ExpectZeroRuleBranch(policycode.CommandRecordsNotAvailable.String(), "steps[0].reach", hoststate.ExpectedZeroFalse, dbDiscoveryReach)
	tracker.ExpectZeroRuleBranch(policycode.PythonDatabaseProtected.String(), "steps[1].reach", hoststate.ExpectedZeroFalse, dbDiscoveryReach)
	const citedRecordReach = "ResolveUncreditedCitation fills citation_uncredited_query only when gc.Reach.RecordRelation admits the cited relation, which requires ProgramMode(\"sqlite3\", \"query\") on the same request, and the step runs exactly that query"
	for _, code := range []policycode.Code{
		policycode.InvestCitationUnverifiable, policycode.InvestHandleNotObserved, policycode.MidTurnNoteHandleUnground,
		policycode.SubmitVerdictCitationUngrounded, policycode.SynthCitationUnverifiable, policycode.SynthHandleNotInLegs,
		policycode.WorkerEvidenceHandleUnknown,
	} {
		tracker.ExpectZeroRuleBranch(code.String(), "steps[0].reach", hoststate.ExpectedZeroFalse, citedRecordReach)
	}
	tracker.ExpectZeroRuleBranch(policycode.CommandDatabaseOperandProtected.String(), "steps[1].reach", hoststate.ExpectedZeroFalse,
		"step.when paintedwolf.database_python requires gc.Reach.AcceptsField(\"python\", \"module\") in BlockPlane, which structurally implies Sequence(python, module=portablepython.help) == true")
	tracker.ExpectZeroRuleBranch(policycode.PythonDatabaseProtected.String(), "steps[0].reach", hoststate.ExpectedZeroFalse,
		"step.when paintedwolf.database_python requires gc.Reach.AcceptsField(\"python\", \"module\") in BlockPlane, which structurally implies Sequence(python, module=portablepython.help) == true")
}

type namedWorkerResolver struct {
	ctx      context.Context
	profiles map[string]string
	memo     sync.Map
}

func newNamedWorkerResolver(ctx context.Context, s *Stock) (*namedWorkerResolver, error) {
	defs, err := agentdef.LoadEffectiveWithCatalog(s.Catalog)
	if err != nil {
		return nil, err
	}
	profiles := make(map[string]string, len(defs))
	for _, d := range defs {
		profiles[d.ID] = d.ToolProfile
	}
	return &namedWorkerResolver{ctx: ctx, profiles: profiles}, nil
}

// CoordinatorNamedAgentResolver returns a thread-safe named-agent authority resolver
// parameterized by st's actual session mode, posture, workspace topology, and settings.
func CoordinatorNamedAgentResolver(ctx context.Context, s *Stock, st hoststate.CoordinatorState) (func(string) (toolvocabtest.ActorAuthority, error), error) {
	nr, err := newNamedWorkerResolver(ctx, s)
	if err != nil {
		return nil, err
	}
	return nr.forCoordinatorState(st), nil
}

func (nr *namedWorkerResolver) forCoordinatorState(st hoststate.CoordinatorState) func(string) (toolvocabtest.ActorAuthority, error) {
	return func(agentID string) (toolvocabtest.ActorAuthority, error) {
		profID, ok := nr.profiles[agentID]
		if !ok {
			return toolvocabtest.ActorAuthority{}, fmt.Errorf("unknown agent %q", agentID)
		}
		rev := ""
		if st.Overlay.Catalog != nil {
			rev = st.Overlay.Catalog.Revision
		}
		key := fmt.Sprintf("%s|%s|%s|%d|%t|%t|%t|%t|%t|%s|%s",
			rev, st.SessionMode, st.Posture, st.RootCount,
			st.HasGit, st.HasAnyGitRoot, st.WebSearch, st.Vision, st.CommandExternalHidden, st.ApprovalPosture, agentID)
		if cached, found := nr.memo.Load(key); found {
			return cached.(toolvocabtest.ActorAuthority), nil
		}
		// The worker sees the coordinator's roots: a non-git primary is a
		// non-git branch view, and any other git root is a secondary one.
		view := hoststate.BranchMainGit
		if !st.HasGit {
			view = hoststate.BranchMainNonGit
		}
		wAuth, err := hoststate.FreezeWorkerAuthority(nr.ctx, hoststate.WorkerState{
			AgentID:               agentID,
			BranchView:            view,
			SecondaryRootGit:      st.HasAnyGitRoot,
			ToolProfile:           profID,
			ParentSessionMode:     st.SessionMode,
			Posture:               st.Posture,
			RootCount:             st.RootCount,
			HasGit:                st.HasGit,
			HasAnyGitRoot:         st.HasAnyGitRoot,
			WebSearch:             st.WebSearch,
			Vision:                st.Vision,
			CommandExternalHidden: st.CommandExternalHidden,
			ApprovalPosture:       st.ApprovalPosture,
			Overlay:               st.Overlay,
		})
		if err != nil {
			return toolvocabtest.ActorAuthority{}, err
		}
		actor := wAuth.ActorAuthority()
		nr.memo.Store(key, actor)
		return actor, nil
	}
}

func renderCacheKeyForVars(templateID, catalogRevision string, selectedUnits []string, fullVars map[string]any) string {
	if key := hoststate.RenderCacheKey(templateID, catalogRevision, selectedUnits, fullVars); key != "" {
		return key
	}
	projected, ok := projectCacheableValue(reflect.ValueOf(fullVars)).(map[string]any)
	if !ok {
		return ""
	}
	return hoststate.RenderCacheKey(templateID, catalogRevision, selectedUnits, projected)
}

func projectCacheableValue(v reflect.Value) any {
	if !v.IsValid() {
		return nil
	}
	for v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Bool:
		return v.Bool()
	case reflect.String:
		return v.String()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return v.Uint()
	case reflect.Float32, reflect.Float64:
		return v.Float()
	case reflect.Slice, reflect.Array:
		out := make([]any, v.Len())
		for i := 0; i < v.Len(); i++ {
			out[i] = projectCacheableValue(v.Index(i))
		}
		return out
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return fmt.Sprintf("%v", v.Interface())
		}
		out := make(map[string]any, v.Len())
		iter := v.MapRange()
		for iter.Next() {
			out[iter.Key().String()] = projectCacheableValue(iter.Value())
		}
		return out
	case reflect.Struct:
		t := v.Type()
		out := make(map[string]any, v.NumField()+1)
		out["__type__"] = t.String()
		for i := 0; i < v.NumField(); i++ {
			f := t.Field(i)
			if f.IsExported() {
				out[f.Name] = projectCacheableValue(v.Field(i))
			}
		}
		return out
	default:
		return v.Type().String()
	}
}

func checkWatchProjection(ctx context.Context, states []hoststate.CoordinatorState, sum *CartesianSummary) error {
	rootsSeen := map[int]bool{}
	for _, st := range states {
		if st.Excluded || st.PackOverlayID != "stock" || st.SessionMode != api.SessionModeAgent ||
			st.TurnProfile.SurfaceID != "implement_investigate" || st.RootCount > 1 || rootsSeen[st.RootCount] {
			continue
		}
		rootsSeen[st.RootCount] = true
		for _, projectChat := range []bool{false, true} {
			st.ProjectChat = projectChat
			for _, live := range []bool{false, true} {
				label := fmt.Sprintf("Watch projection roots=%d project=%t active=%t", st.RootCount, projectChat, live)
				sum.markCase(label)
				auth, err := hoststate.FreezeTurnAuthorityWithResources(ctx, st, toolcontract.ResourcePresence{Watches: live})
				if err != nil {
					return err
				}
				if !slices.Contains(auth.Offered, "watch") ||
					slices.Contains(auth.Offered, "watch_control") != live ||
					auth.Reach.AcceptsField("watch", "standing") != projectChat {
					sum.Violations = append(sum.Violations, label+": live Watch controls or project-only standing schema are incorrect")
				}
				for _, kind := range []string{"process_done", "file_change", "git_ref"} {
					want := kind == "process_done" || st.RootCount > 0
					if auth.Reach.AcceptsEnumValue("watch", "conditions.kind", kind) != want {
						sum.Violations = append(sum.Violations, fmt.Sprintf("%s: Watch condition %s availability should be %t", label, kind, want))
					}
				}
			}
		}
		if len(rootsSeen) == 2 {
			return nil
		}
	}
	sum.Violations = append(sum.Violations, "Watch projection needs stock recipients with and without an attached root")
	return nil
}
