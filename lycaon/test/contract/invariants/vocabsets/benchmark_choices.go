package vocabsets

import (
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Each reviewed role names every coincident catalog. The check accounts
// for each collision separately, including domain removal and additions.
func independentUses() []invariants.Exemption {
	var reviewed []invariants.Exemption
	review := func(file, binding, shape, tokens, reason string, domains ...string) {
		for _, domain := range domains {
			reviewed = append(reviewed, invariants.Exemption{Key: copyIdentity(file, binding, shape, domain, strings.Fields(tokens)), Reason: reason})
		}
	}
	review("scripts/harness/tool_outcomes.py", "=FAILED_TOOL_OUTCOMES/frozenset()/set", "set", "error rejected", "A failed tool result is independent of the invocation lifecycle, which also admits interruption. The runner contract verifies the Go ToolResult outcomes.", "InvocationStatus")
	review("scripts/linux_release/installed_cases/native_package/native.py", "command/=buffers/dictionary", "dict", "stderr stdout", "The native package guest always reads both piped descriptors. A size bound is checked on each selected bytearray before extending it.", "InvocationOutputStream")
	review("scripts/linux_release/campaign/runtime.py", "=PROCESS_STREAMS/tuple", "tuple", "stderr stdout", "The installed package harness captures both OS pipes in a fixed order even if invocation output supports additional streams.", "InvocationOutputStream")
	review("scripts/bialy/custom_model/data.py", "check_capture/any()/comparison_operator/tuple", "tuple", "developer system", "The training capture must contain a nonempty system or developer instruction before it can serve as a supervised example.", "ContentAuthority")
	reviewed = append(reviewed, invariants.Exemption{
		Key:    reviewedCount(copyIdentity("scripts/bialy/retention_eval.py", "bootstrap/return_statement/dictionary", "dict", "FindingLevel", []string{"high", "low"}), 2),
		Reason: "The bootstrap estimates confidence bounds. Its empty and measured results share lower and upper output fields independently of diagnostic severity.",
	})
	review("scripts/coordinator-benchmark/catalog_feed_search/families/cf07_g01.py", "=G01_COMMANDS/tuple", "tuple", "find grep summarize wc", "G01 measures four command routes independently of evidence categorization.", "evidence-kinds")
	review("scripts/coordinator-benchmark/grounding/suites/gb03_evidence/slots_minting_history.py", "_run_v03_08/=ok/bool()/comparison_operator/set", "set", "trusted untrusted", "The history oracle requires an observed trust tier after supersession and excludes unavailable provenance.", "ContentTrustTier")
	review("scripts/coordinator-benchmark/ledger.py", "=OVERLAY_DECISIONS/vocab_catalog.require_declared_members()/tuple", "tuple", "merged rejected", "The benchmark accepts only decisions an actor can make. An aborted overlay settles without a decision.", "WorkerMergeStatus")
	review("scripts/coordinator-benchmark/portable_command/live.py", "validate_manifest/comparison_operator/list", "list", "large medium small", "Model tiers have a fixed sampling order independent of report size.", "CompletionReportAskEffort")
	review("scripts/coordinator-benchmark/portable_command/observe.py", "build_observation/=progress_events/require_declared_members()/tuple", "tuple", "committed rejected unknown", "The progress oracle checks attempted receipts via explicit positive require_declared_members, excluding no-op and running states.", "CommandProgramProgressState", "CommandProgressReceiptState", "InvocationProgressRecordState", "InvocationProgressState")
	review("scripts/coordinator-benchmark/portable_command/reporting.py", "_scope_denial_without_effects/=allowed_states/require_declared_members()/tuple", "tuple", "completed refused", "The scoped denial control permits only explicit positive completed or refused states among siblings via require_declared_members.", "ActionResultOutcome", "CommandActivityState", "CommandExecutionState", "InvocationExecutionState", "TurnOutcomeKind")
	review("scripts/coordinator-benchmark/secrets/model.py", "=ORIGINS/dictionary", "dict", "ask_user_response composer_marked cookie_jar detected file_marked generated settings_entered token_jar", "The independent custody oracle assigns an expected default scope and controlling party to every origin.", "ManagedSecretOrigin")
	review("scripts/coordinator-benchmark/smoke_workers.py", "swapped_decisions/for_statement/=row/settled()/vocab_catalog.require_declared_members()/tuple", "tuple", "complete failed", "The unfinished report control exercises pending overlays on explicit positive complete and failed worker jobs only via require_declared_members.", "BriefingAttemptStatus", "BriefingTargetAttemptStatus", "CodeScanStatus", "EditorMutationStatus", "PromptSubmissionStatus", "TurnStatus", "WorkerStatus", "WorkerSummaryStatus", "WorkflowRunStatus")
	review("scripts/coordinator-benchmark/wait_watch/suite_ww07.py", "run_c25_sidecar_dispatch_restart/=dispatched/require_declared_members()/tuple", "tuple", "completed queued running", "The restart witness needs a run and session at explicit positive dispatch or immediate completion via require_declared_members. Waiting for an actor cannot satisfy the probe.", "SourceFileRequestState", "SourceOperationState", "WatchRunStatus")
	review("scripts/coordinator-benchmark/wait_watch/suite_ww08.py", "_measure_pending_payload/for_statement/comparison_operator/set", "set", "developer system", "The guidance audit inspects only instruction-bearing chat roles.", "ContentAuthority")
	review("scripts/coordinator-benchmark/wea/native_den_macos.py", "run_macos_tauri_native/return_statement/_save()/blocked_native_den()/focus_transition/dictionary", "dict", "after before", "These named fields record observed values for later comparison, independent of display choices or search categories.", "SourceComparisonDisplayMode", "SourceComparisonLineSide")
	review("scripts/coordinator-benchmark/wea/tb03_tb04_sidecar_runner.py", "_slot_w09_04_receipt_stale_after_landing/return_statement/dictionary/typed_result/dictionary", "dict", "after before", "These named fields record observed values for later comparison, independent of display choices or search categories.", "SourceComparisonDisplayMode", "SourceComparisonLineSide")
	review("scripts/coordinator-benchmark/wea/tb06_sidecar_runner.py", "_drive_e09_slot/return_statement/dictionary", "dict", "after before", "These named fields record observed values for later comparison, independent of display choices or search categories.", "SourceComparisonDisplayMode", "SourceComparisonLineSide")
	review("scripts/coordinator-benchmark/wea/tb10_history.py", "exercise_landed_history/checks.update()/rewind_refused/comparison_operator/require_declared_members()/tuple", "tuple", "rewind_blocked rewind_plan_changed", "The history control requires explicit refusal of a blocked or changed rewind plan.", "ApiErrorCode")
	review("scripts/linux_release/installed_cases/mcp_fixture/server.py", "Fixture/rpc/return_statement/dictionary/error/dictionary", "dict", "code message", "A JSON-RPC error has an integer code and message independently of search results.", "SearchHitKind")
	review("scripts/linux_release/installed_cases/provider.py", "ProviderFixture/completion/=text_only/all()/comparison_operator/set", "set", "developer system user", "The installed provider fixture identifies initial instruction and user turns before tool interactions.", "ContentAuthority")
	review("scripts/linux_release/installed_cases/wayland/session.py", "PureWaylandSession/streams/return_statement/dictionary", "dict", "stderr stdout", "This collects the two actual subprocess pipes independently of recorded invocation streams.", "InvocationOutputStream")
	review("scripts/verification_results.py", "=GO_EXECUTED_ACTIONS/tuple", "tuple", "fail pass", "Go test2json reports executed tests separately from skips and package events.", "ActionResultOutcome")
	review("scripts/vitest-digest.py", "main/write_timings/for_statement/for_statement/comparison_operator/set", "set", "failed passed", "Vitest counts executed assertions separately from skipped or pending assertions.", "ActionResultOutcome", "SourceVerdict")
	review("scripts/vitest-digest.py", "main/=reported_failure/comparison_operator/tuple", "tuple", "failed interrupted", "Vitest run termination reasons do not classify individual assertions or product operations.", "ActionResultOutcome", "CommandActivityState", "CommandExecutionState", "CommandProgramState", "InvocationExecutionState", "InvocationProgramState", "PromptSubmissionStatus", "SourceFileRequestState", "SourceOperationState", "TurnStatus", "WorkflowBoundaryKind", "WorkflowRunStatus")
	review("scripts/linux_release/repository_objects.py", "=ACTIVATION_STATES/set", "set", "completed pending", "Linux release repository activation states are independent of standing watch run statuses.", "WatchRunStatus")
	review("scripts/coordinator-benchmark/catalog_feed_search/families/cf05_generators.py", "generate_f04_case/=routes/tuple", "tuple", "copy create delete rename write", "F04 deterministic seeded benchmark cycles through five single-file write routes in fixed order, independent of the full SourceMutationKind storage vocabulary.", "SourceMutationKind")
	review("lycaon-den/src/components/first-time-tips/FirstTimeTipsLayer.tsx", "placementOrder/perpendicular.top", "array", "left right", "Perpendicular fallback order for a tooltip is independent of mouse input.", "BrowserButton")
	review("lycaon-den/src/components/first-time-tips/FirstTimeTipsLayer.tsx", "placementOrder/perpendicular.bottom", "array", "left right", "Perpendicular fallback order for a tooltip is independent of mouse input.", "BrowserButton")
	review("lycaon/internal/actioncard/python.go", "pythonResult=parts.Row", "slice", "changed result", "Python cards order result before changes. This is a display choice among the available facts.", "ActionFactKind")
	review("lycaon/internal/actioncard/terminal.go", "terminalResult=parts.Row", "slice", "result steps", "Successful terminal cards place the stated result before the step count.", "ActionFactKind")
	review("lycaon/internal/actioncard/typed.go", "defaultRow", "slice", "process result", "A default card prioritizes process and result ahead of supplemental detail.", "ActionFactKind")
	review("lycaon/internal/actioncard/typed.go", "defaultRow", "slice", "captured changed found steps", "The secondary row prefers findings and changes before steps or captures.", "ActionFactKind")
	review("lycaon/internal/actioncard/workers.go", "workerResultParts", "slice", "result worker", "Worker cards identify the worker before reporting the action result.", "ActionFactKind")
	review("lycaon/internal/api/contractfixture/reports_fixtures.go", "*ReportTestHarness.SeedFindings", "map", "high info", "The report fixture seeds two sample severity buckets to model a sparse finding set.", "FindingLevel")
	review("lycaon/internal/programtest/fixture.go", "New", "slice", "read write", "The program fixture installs read and write handlers to exercise file effects.", "TaskScopeMode", "evidence-kinds")
	review("lycaon/internal/pythonruntime/observer.go", "ReferencePlaceStreams", "slice", "stderr stdout", "Python reports its two guest output descriptors in display order, independent of retained invocation artifacts.", "InvocationOutputStream")
	review("lycaon/internal/scan/configuration/budget.go", "NewFindingBudget=cfg.Prioritize", "slice", "error warning", "This fallback orders hints by default when no scanner budget overrides are supplied.", "ScanGuidanceSeverity")
	review("lycaon/internal/scan/guidance.go", "*GuidanceProvider.renderGuidance=row", "map", "code message", "Each injected scan summary carries a code and message, then any available fix and count.", "SearchHitKind")
	review("lycaon/internal/session/loopguard/doom_loop.go", "=doomLoopQuestionArgs", "map", "find grep recall", "Search repetition keys include only tools with a scope-independent question, separate from the evidence taxonomy.", "evidence-kinds")
	review("lycaon/internal/session/sandbox_local_network_broker.go", "combinedPortAxes", "slice", "local_listen loopback_connect", "The combined local port review checks both listener and connector axes. Consequence codes describe a different part of the approval.", "ConsequenceCode")
	review("lycaon/internal/testutil/text_encoding.go", "SelfIdentifyingTextEncodings", "slice", "utf-16be-bom utf-16le-bom utf-8 utf-8-bom", "This independent text encoder provides fixtures only for implicitly detectable representations.", "SourceEncoding")
	review("lycaon/internal/tools/toolstest/registry.go", "NewRegistry", "slice", "read write", "The registry fixture selects a minimal pair of file handlers, independent of scope modes and evidence sources.", "TaskScopeMode", "evidence-kinds")
	review("lycaon/internal/hostfact/hostfact.go", "AllRoles", "slice", "coordinator worker", "Session topology roles (coordinator, worker) are distinct from LLMCaller usage accounting buckets (which include summarizer).", "LLMCaller")
	review("lycaon/internal/worker/worker_tools.go", "RegisterWorkerTools", "map", "instruct_worker shelve_overlay worker_history", "This service installs concrete handlers for its three worker operations. The shared tool catalog includes handlers installed by other services.", "tool-names")
	return reviewed
}
