package vocabsets

import (
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Each reviewed role names every coincident catalog. The check accounts
// for each collision separately, including domain removal and additions.
func independentUses() []invariants.Exemption {
	var reviewed []invariants.Exemption
	review := func(file, binding, tokens, reason string, domains ...string) {
		for _, domain := range domains {
			reviewed = append(reviewed, invariants.Exemption{Key: copyIdentity(file, binding, domain, strings.Fields(tokens)), Reason: reason})
		}
	}
	review("scripts/harness/tool_outcomes.py", "=FAILED_TOOL_OUTCOMES/frozenset()/set", "error rejected", "A failed tool result is independent of the invocation lifecycle, which also admits interruption. The runner contract verifies the Go ToolResult outcomes.", "InvocationStatus")
	review("scripts/linux_release/installed_cases/native_package/native.py", "command/=buffers/dictionary", "stderr stdout", "The native package guest always reads both piped descriptors. A size bound is checked on each selected bytearray before extending it.", "InvocationOutputStream")
	review("scripts/linux_release/campaign/runtime.py", "=PROCESS_STREAMS/tuple", "stderr stdout", "The installed package harness captures both OS pipes in a fixed order even if invocation output supports additional streams.", "InvocationOutputStream")
	review("scripts/linux_release/repository_objects.py", "=ACTIVATION_STATES/set", "completed pending", "The release repository tracks an interrupted or committed activation independently of watch scheduling.", "WatchRunStatus")
	review("scripts/bialy/custom_model/data.py", "check_capture/any()/comparison_operator/tuple", "developer system", "The training capture must contain a nonempty system or developer instruction before it can serve as a supervised example.", "ContentAuthority")
	review("scripts/bialy/retention_eval.py", "bootstrap/return_statement/dictionary", "high low", "Retention labels stratify benchmark examples by salience, independently of diagnostic severity.", "FindingLevel")
	review("scripts/coordinator-benchmark/catalog_feed_search/families/cf05_generators.py", "generate_f04_case/=routes/tuple", "copy create delete rename write", "F04 fixes the ordered mutation sample. Adding a restore or batch route would remap historical seeds.", "SourceMutationKind")
	review("scripts/coordinator-benchmark/catalog_feed_search/families/cf07_g01.py", "=G01_COMMANDS/tuple", "find grep summarize wc", "G01 measures four command routes independently of evidence categorization.", "evidence-kinds")
	review("scripts/coordinator-benchmark/grounding/suites/gb03_evidence/slots_minting_history.py", "_run_v03_08/=ok/bool()/comparison_operator/set", "trusted untrusted", "The history oracle requires an observed trust tier after supersession and excludes unavailable provenance.", "ContentTrustTier")
	review("scripts/coordinator-benchmark/ledger.py", "=OVERLAY_DECISIONS/vocab_catalog.require_declared_members()/tuple", "merged rejected", "The benchmark accepts only decisions an actor can make. An aborted overlay settles without a decision.", "WorkerMergeStatus")
	review("scripts/coordinator-benchmark/portable_command/live.py", "validate_manifest/comparison_operator/list", "large medium small", "Model tiers have a fixed sampling order independent of report size.", "CompletionReportAskEffort")
	review("scripts/coordinator-benchmark/portable_command/observe.py", "build_observation/=progress_events/require_declared_members()/tuple", "committed rejected unknown", "The progress oracle checks attempted receipts, excluding no-op and running states.", "CommandProgramProgressState", "CommandProgressReceiptState", "InvocationProgressRecordState", "InvocationProgressState")
	review("scripts/coordinator-benchmark/portable_command/reporting.py", "_scope_denial_without_effects/all()/comparison_operator/set", "completed refused", "The scoped denial control permits only success or refusal among siblings. An interrupted setup invalidates the comparison.", "ActionResultOutcome", "CommandActivityState", "CommandExecutionState", "InvocationExecutionState", "TurnOutcomeKind")
	review("scripts/coordinator-benchmark/secrets/model.py", "=ORIGINS/dictionary", "ask_user_response composer_marked cookie_jar detected file_marked generated settings_entered token_jar", "The independent custody oracle assigns an expected default scope and controlling party to every origin.", "ManagedSecretOrigin")
	review("scripts/coordinator-benchmark/smoke_boundaries.py", "probe_denied_service/settled/comparison_operator/set", "completed error rejected", "The smoke probe requires a completed attempt or explicit rejection or error, excluding unfinished invocations.", "InvocationStatus")
	review("scripts/coordinator-benchmark/smoke_workers.py", "swapped_decisions/for_statement/=row/settled()/set", "complete failed", "The unfinished report control exercises pending overlays on completed and failed jobs only.", "BriefingAttemptStatus", "BriefingTargetAttemptStatus", "CodeScanStatus", "EditorMutationStatus", "PromptSubmissionStatus", "TurnStatus", "WorkerStatus", "WorkerSummaryStatus", "WorkflowRunStatus")
	review("scripts/coordinator-benchmark/wait_watch/suite_ww07.py", "run_c25_sidecar_dispatch_restart/=dispatched/require_declared_members()/tuple", "completed queued running", "The restart witness needs a run and session at dispatch or immediate completion. Waiting for an actor cannot satisfy the probe.", "SourceFileRequestState", "SourceOperationState", "WatchRunStatus")
	review("scripts/coordinator-benchmark/wait_watch/suite_ww08.py", "_measure_pending_payload/for_statement/comparison_operator/set", "developer system", "The guidance audit inspects only instruction-bearing chat roles.", "ContentAuthority")
	review("scripts/coordinator-benchmark/wea/native_den_macos.py", "run_macos_tauri_native/return_statement/_save()/dictionary/focus_transition/dictionary", "after before", "These named fields record observed values for later comparison, independent of display choices or search categories.", "SourceComparisonDisplayMode", "SourceComparisonLineSide")
	review("scripts/coordinator-benchmark/wea/tb03_tb04_sidecar_runner.py", "_slot_w09_04_receipt_stale_after_landing/return_statement/dictionary/typed_result/dictionary", "after before", "These named fields record observed values for later comparison, independent of display choices or search categories.", "SourceComparisonDisplayMode", "SourceComparisonLineSide")
	review("scripts/coordinator-benchmark/wea/tb06_sidecar_runner.py", "_drive_e09_slot/return_statement/dictionary", "after before", "These named fields record observed values for later comparison, independent of display choices or search categories.", "SourceComparisonDisplayMode", "SourceComparisonLineSide")
	review("scripts/coordinator-benchmark/wea/tb10_history.py", "exercise_landed_history/checks.update()/rewind_refused/comparison_operator/require_declared_members()/tuple", "rewind_blocked rewind_plan_changed", "The history control requires explicit refusal of a blocked or changed rewind plan.", "ApiErrorCode")
	review("scripts/linux_release/installed_cases/mcp_fixture/server.py", "Fixture/rpc/return_statement/dictionary/error/dictionary", "code message", "A JSON-RPC error has an integer code and message independently of search results.", "SearchHitKind")
	review("scripts/linux_release/installed_cases/provider.py", "ProviderFixture/completion/=text_only/all()/comparison_operator/set", "developer system user", "The installed provider fixture identifies initial instruction and user turns before tool interactions.", "ContentAuthority")
	review("scripts/linux_release/installed_cases/wayland/session.py", "PureWaylandSession/streams/return_statement/dictionary", "stderr stdout", "This collects the two actual subprocess pipes independently of recorded invocation streams.", "InvocationOutputStream")
	review("scripts/verification_results.py", "=GO_EXECUTED_ACTIONS/tuple", "fail pass", "Go test2json reports executed tests separately from skips and package events.", "ActionResultOutcome")
	review("scripts/vitest-digest.py", "main/write_timings/for_statement/for_statement/comparison_operator/set", "failed passed", "Vitest counts executed assertions separately from skipped or pending assertions.", "ActionResultOutcome", "SourceVerdict")
	review("scripts/vitest-digest.py", "main/=reported_failure/comparison_operator/tuple", "failed interrupted", "Vitest run termination reasons do not classify individual assertions or product operations.", "ActionResultOutcome", "CommandActivityState", "CommandExecutionState", "CommandProgramState", "InvocationExecutionState", "InvocationProgramState", "PromptSubmissionStatus", "SourceFileRequestState", "SourceOperationState", "TurnStatus", "WorkflowBoundaryKind", "WorkflowRunStatus")
	review("lycaon-den/src/components/first-time-tips/FirstTimeTipsLayer.tsx", "placementOrder/perpendicular.top", "left right", "Perpendicular fallback order for a tooltip is independent of mouse input.", "BrowserButton")
	review("lycaon-den/src/components/first-time-tips/FirstTimeTipsLayer.tsx", "placementOrder/perpendicular.bottom", "left right", "Perpendicular fallback order for a tooltip is independent of mouse input.", "BrowserButton")
	review("lycaon/internal/actioncard/python.go", "pythonResult=parts.Row", "changed result", "Python cards order result before changes. This is a display choice among the available facts.", "ActionFactKind")
	review("lycaon/internal/actioncard/terminal.go", "terminalResult=parts.Row", "result steps", "Successful terminal cards place the stated result before the step count.", "ActionFactKind")
	review("lycaon/internal/actioncard/typed.go", "defaultRow", "process result", "A default card prioritizes process and result ahead of supplemental detail.", "ActionFactKind")
	review("lycaon/internal/actioncard/typed.go", "defaultRow", "captured changed found steps", "The secondary row prefers findings and changes before steps or captures.", "ActionFactKind")
	review("lycaon/internal/actioncard/workers.go", "workerResultParts", "result worker", "Worker cards identify the worker before reporting the action result.", "ActionFactKind")
	review("lycaon/internal/api/contractfixture/reports_fixtures.go", "*ReportTestHarness.SeedFindings", "high info", "The report fixture seeds two sample severity buckets to model a sparse finding set.", "FindingLevel")
	review("lycaon/internal/contribution/action_kinds.go", "=actionKindSpecs/api.ContributionActionMCPTool/Results", "discard output", "The action-kind declaration chooses which result sinks an MCP invocation may use.", "ContributionResultTreatment")
	review("lycaon/internal/hostfact/hostfact.go", "AllRoles", "coordinator worker", "Observation roles name session topology, independent of the model accounting caller.", "LLMCaller")
	review("lycaon/internal/programtest/fixture.go", "New", "read write", "The program fixture installs read and write handlers to exercise file effects.", "TaskScopeMode", "evidence-kinds")
	review("lycaon/internal/pythonruntime/observer.go", "ReferencePlaceStreams", "stderr stdout", "Python reports its two guest output descriptors in display order, independent of retained invocation artifacts.", "InvocationOutputStream")
	review("lycaon/internal/scan/configuration/budget.go", "NewFindingBudget=cfg.Prioritize", "error warning", "This fallback orders hints by default when no scanner budget overrides are supplied.", "ScanGuidanceSeverity")
	review("lycaon/internal/scan/guidance.go", "*GuidanceProvider.renderGuidance=row", "code message", "Each injected scan summary carries a code and message, then any available fix and count.", "SearchHitKind")
	review("lycaon/internal/session/loopguard/doom_loop.go", "=doomLoopQuestionArgs", "find grep recall", "Search repetition keys include only tools with a scope-independent question, separate from the evidence taxonomy.", "evidence-kinds")
	review("lycaon/internal/session/sandbox_local_network_broker.go", "combinedPortAxes", "local_listen loopback_connect", "The combined local port review checks both listener and connector axes. Consequence codes describe a different part of the approval.", "ConsequenceCode")
	review("lycaon/internal/testutil/text_encoding.go", "SelfIdentifyingTextEncodings", "utf-16be-bom utf-16le-bom utf-8 utf-8-bom", "This independent text encoder provides fixtures only for implicitly detectable representations.", "SourceEncoding")
	review("lycaon/internal/tools/toolstest/registry.go", "NewRegistry", "read write", "The registry fixture selects a minimal pair of file handlers, independent of scope modes and evidence sources.", "TaskScopeMode", "evidence-kinds")
	review("lycaon/internal/worker/worker_tools.go", "RegisterWorkerTools", "instruct_worker shelve_overlay worker_history", "This service installs concrete handlers for its three worker operations. The shared tool catalog includes handlers installed by other services.", "tool-names")
	return reviewed
}
