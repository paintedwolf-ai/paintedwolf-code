import { describe, expect, it } from "vitest";
import * as vocab from "./vocab-groups.generated.ts";
import { isProjectedAttachmentKind, isReferenceKind, type ComposerPendingKind } from "../chat/composer/composer-attachments.ts";
import { isTerminalProgressStep } from "../chat/progress/progress-model.ts";
import { isWorkerTaskActive } from "../chat/session/session-activity.ts";
import { canCancelWorker } from "../chat/worker/workers-model.ts";
import type { WorkerTask } from "./types.ts";
import { TRANSCRIPT_ITEM_KIND_META, isTranscriptItemKind, type TranscriptItemKind } from "../chat/transcript/projection/transcript-item-model.ts";
import { ledgerStateIsAbsent } from "../lib/ledger-display.ts";
import { isActiveScanStatus, isTerminalScanStatus } from "../lib/scan-display.ts";
import { isBackendReachable, isSidecarDisconnected, isSidecarEstablished } from "../platform/connection/sidecar-status.ts";
import { SEARCH_HIT_KIND_META, isSearchHitKind, normalizeSearchHitKind, type SearchHitKind } from "../search/search-result-types.ts";
import { webResearchKindRequiresCredential } from "../settings/research/web-research-providers-model.ts";
import { DEVICE_TO_MIRROR_SECTION, isProjectSettingsMirrorSection } from "../settings/security/project-settings-overlay-copy.ts";
import { isStandingWatchAlertPaused } from "../watches/watches-store.ts";
import { LEG_STATUS_META } from "../workflow/workflow-explain-model.ts";
import { isTerminalWorkflowRunStatus } from "../workflow/workflows-drawer-model.ts";

type GroupSpec = {
  readonly name: string;
  readonly table: Readonly<Record<string, readonly string[]>>;
  readonly isMember: (value: string | undefined) => boolean;
  readonly predicates: Readonly<Record<string, (value: string | undefined) => boolean>>;
};

const GENERATED_VOCAB_SPECS: readonly GroupSpec[] = [
  {
    name: "ActionResultOutcome",
    table: vocab.ACTION_RESULT_OUTCOME_GROUPS,
    isMember: vocab.isActionResultOutcome,
    predicates: { unsuccessful: vocab.isActionResultOutcomeUnsuccessful },
  },
  {
    name: "ApiErrorCode",
    table: vocab.API_ERROR_CODE_GROUPS,
    isMember: vocab.isApiErrorCode,
    predicates: {
      attachment_refusal: vocab.isApiErrorCodeAttachmentRefusal,
      document_too_large: vocab.isApiErrorCodeDocumentTooLarge,
      document_update_refusal: vocab.isApiErrorCodeDocumentUpdateRefusal,
      file_changed: vocab.isApiErrorCodeFileChanged,
      mode_upgrade_refusal: vocab.isApiErrorCodeModeUpgradeRefusal,
      notice_rail_suppressed: vocab.isApiErrorCodeNoticeRailSuppressed,
      search_query_lint: vocab.isApiErrorCodeSearchQueryLint,
      source_analysis_degraded: vocab.isApiErrorCodeSourceAnalysisDegraded,
      source_history_conflict: vocab.isApiErrorCodeSourceHistoryConflict,
      source_only_document: vocab.isApiErrorCodeSourceOnlyDocument,
      source_presentation_history_stale: vocab.isApiErrorCodeSourcePresentationHistoryStale,
      source_presentation_stale: vocab.isApiErrorCodeSourcePresentationStale,
      source_view_moved: vocab.isApiErrorCodeSourceViewMoved,
      source_view_reopen: vocab.isApiErrorCodeSourceViewReopen,
      source_view_retryable: vocab.isApiErrorCodeSourceViewRetryable,
      source_write_conflict: vocab.isApiErrorCodeSourceWriteConflict,
      stale_review: vocab.isApiErrorCodeStaleReview,
      workflow_changed: vocab.isApiErrorCodeWorkflowChanged,
      workflow_exit_stale: vocab.isApiErrorCodeWorkflowExitStale,
      worktree_missing: vocab.isApiErrorCodeWorktreeMissing,
    },
  },
  {
    name: "CommandActivityState",
    table: vocab.COMMAND_ACTIVITY_STATE_GROUPS,
    isMember: vocab.isCommandActivityState,
    predicates: {
      active: vocab.isCommandActivityStateActive,
      settled: vocab.isCommandActivityStateSettled,
      unsuccessful: vocab.isCommandActivityStateUnsuccessful,
    },
  },
  {
    name: "CommandExecutionState",
    table: vocab.COMMAND_EXECUTION_STATE_GROUPS,
    isMember: vocab.isCommandExecutionState,
    predicates: {
      terminal: vocab.isCommandExecutionStateTerminal,
      unadmitted: vocab.isCommandExecutionStateUnadmitted,
    },
  },
  {
    name: "CommandProgramState",
    table: vocab.COMMAND_PROGRAM_STATE_GROUPS,
    isMember: vocab.isCommandProgramState,
    predicates: {
      active: vocab.isCommandProgramStateActive,
      terminal: vocab.isCommandProgramStateTerminal,
      unsuccessful: vocab.isCommandProgramStateUnsuccessful,
    },
  },
  {
    name: "CompletionLegStatus",
    table: vocab.COMPLETION_LEG_STATUS_GROUPS,
    isMember: vocab.isCompletionLegStatus,
    predicates: { unfinished: vocab.isCompletionLegStatusUnfinished },
  },
  {
    name: "DraftStatus",
    table: vocab.DRAFT_STATUS_GROUPS,
    isMember: vocab.isDraftStatus,
    predicates: {
      discarded: vocab.isDraftStatusDiscarded,
      open: vocab.isDraftStatusOpen,
      settled: vocab.isDraftStatusSettled,
    },
  },
  {
    name: "FindingLedgerState",
    table: vocab.FINDING_LEDGER_STATE_GROUPS,
    isMember: vocab.isFindingLedgerState,
    predicates: {
      absent: vocab.isFindingLedgerStateAbsent,
      open: vocab.isFindingLedgerStateOpen,
    },
  },
  {
    name: "InvocationStatus",
    table: vocab.INVOCATION_STATUS_GROUPS,
    isMember: vocab.isInvocationStatus,
    predicates: {
      terminal: vocab.isInvocationStatusTerminal,
      unsuccessful: vocab.isInvocationStatusUnsuccessful,
    },
  },
  {
    name: "LocalRuntimeState",
    table: vocab.LOCAL_RUNTIME_STATE_GROUPS,
    isMember: vocab.isLocalRuntimeState,
    predicates: {
      busy: vocab.isLocalRuntimeStateBusy,
      usable: vocab.isLocalRuntimeStateUsable,
    },
  },
  {
    name: "MessageOrigin",
    table: vocab.MESSAGE_ORIGIN_GROUPS,
    isMember: vocab.isMessageOrigin,
    predicates: { externally_authored: vocab.isMessageOriginExternallyAuthored },
  },
  {
    name: "ProgressState",
    table: vocab.PROGRESS_STATE_GROUPS,
    isMember: vocab.isProgressState,
    predicates: { terminal: vocab.isProgressStateTerminal },
  },
  {
    name: "SessionStatus",
    table: vocab.SESSION_STATUS_GROUPS,
    isMember: vocab.isSessionStatus,
    predicates: { working: vocab.isSessionStatusWorking },
  },
  {
    name: "SourceContentAvailability",
    table: vocab.SOURCE_CONTENT_AVAILABILITY_GROUPS,
    isMember: vocab.isSourceContentAvailability,
    predicates: {
      readable: vocab.isSourceContentAvailabilityReadable,
      restorable: vocab.isSourceContentAvailabilityRestorable,
    },
  },
  {
    name: "SearchHitKind",
    table: vocab.SEARCH_HIT_KIND_GROUPS,
    isMember: vocab.isSearchHitKind,
    predicates: {
      code_leg: vocab.isSearchHitKindCodeLeg,
    },
  },
  {
    name: "SourceOperationState",
    table: vocab.SOURCE_OPERATION_STATE_GROUPS,
    isMember: vocab.isSourceOperationState,
    predicates: {
      recoverable: vocab.isSourceOperationStateRecoverable,
      stopped: vocab.isSourceOperationStateStopped,
      terminal: vocab.isSourceOperationStateTerminal,
    },
  },
  {
    name: "WorkerStatus",
    table: vocab.WORKER_STATUS_GROUPS,
    isMember: vocab.isWorkerStatus,
    predicates: {
      executing: vocab.isWorkerStatusExecuting,
      in_progress: vocab.isWorkerStatusInProgress,
      terminal: vocab.isWorkerStatusTerminal,
      unsuccessful: vocab.isWorkerStatusUnsuccessful,
    },
  },
  {
    name: "WorkerSummaryStatus",
    table: vocab.WORKER_SUMMARY_STATUS_GROUPS,
    isMember: vocab.isWorkerSummaryStatus,
    predicates: {
      finished: vocab.isWorkerSummaryStatusFinished,
      reactable: vocab.isWorkerSummaryStatusReactable,
      resumable: vocab.isWorkerSummaryStatusResumable,
      succeeded: vocab.isWorkerSummaryStatusSucceeded,
      unfinished: vocab.isWorkerSummaryStatusUnfinished,
    },
  },
  {
    name: "WorkflowRunStatus",
    table: vocab.WORKFLOW_RUN_STATUS_GROUPS,
    isMember: vocab.isWorkflowRunStatus,
    predicates: {
      active: vocab.isWorkflowRunStatusActive,
      controllable: vocab.isWorkflowRunStatusControllable,
      terminal: vocab.isWorkflowRunStatusTerminal,
    },
  },
];

describe("generated vocabulary groupings", () => {
  it("covers every generated vocab value and agrees with every declared group predicate", () => {
    for (const spec of GENERATED_VOCAB_SPECS) {
      const values = Object.keys(spec.table);
      expect(values.length, `${spec.name} should declare values`).toBeGreaterThan(0);

      for (const value of values) {
        expect(spec.isMember(value), `${spec.name}: ${value} isMember`).toBe(true);
        const declaredGroups = spec.table[value]!;
        for (const [group, predicate] of Object.entries(spec.predicates)) {
          expect(
            predicate(value),
            `${spec.name}.${group}(${value})`,
          ).toBe(declaredGroups.includes(group));
        }
      }

      for (const unknown of [undefined, "", "__undeclared_vocab_value__"]) {
        expect(spec.isMember(unknown), `${spec.name}: unknown ${String(unknown)}`).toBe(false);
        for (const [group, predicate] of Object.entries(spec.predicates)) {
          expect(predicate(unknown), `${spec.name}.${group}(${String(unknown)})`).toBe(false);
        }
      }
    }
  });

  it("aligns Den consumer predicates with declared vocabulary properties", () => {
    for (const state of Object.keys(vocab.PROGRESS_STATE_GROUPS)) {
      expect(isTerminalProgressStep(state)).toBe(vocab.isProgressStateTerminal(state));
    }
    for (const status of Object.keys(vocab.WORKER_STATUS_GROUPS) as (keyof typeof vocab.WORKER_STATUS_GROUPS)[]) {
      expect(isWorkerTaskActive(status)).toBe(vocab.isWorkerStatusExecuting(status));
      expect(canCancelWorker({ status } as WorkerTask)).toBe(!vocab.isWorkerStatusTerminal(status));
    }
    expect(canCancelWorker({ status: "__unknown_status__" } as unknown as WorkerTask)).toBe(false);
    for (const state of Object.keys(vocab.FINDING_LEDGER_STATE_GROUPS) as (keyof typeof vocab.FINDING_LEDGER_STATE_GROUPS)[]) {
      expect(ledgerStateIsAbsent(state)).toBe(vocab.isFindingLedgerStateAbsent(state));
    }
    for (const status of Object.keys(vocab.WORKFLOW_RUN_STATUS_GROUPS) as (keyof typeof vocab.WORKFLOW_RUN_STATUS_GROUPS)[]) {
      expect(isTerminalWorkflowRunStatus(status)).toBe(vocab.isWorkflowRunStatusTerminal(status));
    }
  });

  it("keeps exhaustive Den union tables total over every declared member", () => {
    const transcriptKinds = Object.keys(TRANSCRIPT_ITEM_KIND_META) as TranscriptItemKind[];
    for (const kind of transcriptKinds) {
      expect(isTranscriptItemKind(kind)).toBe(true);
    }
    expect(isTranscriptItemKind(undefined)).toBe(false);
    expect(isTranscriptItemKind("__unknown_row__")).toBe(false);

    const hitKinds = Object.keys(vocab.SEARCH_HIT_KIND_GROUPS) as SearchHitKind[];
    expect(Object.keys(SEARCH_HIT_KIND_META).sort()).toEqual([...hitKinds].sort());
    for (const kind of hitKinds) {
      expect(isSearchHitKind(kind)).toBe(true);
      expect(normalizeSearchHitKind(` ${kind.toUpperCase()} `)).toBe(kind);
    }
    expect(normalizeSearchHitKind("__unknown_hit__")).toBeUndefined();

    for (const status of ["connected", "connecting", "reconnecting", "disconnected"] as const) {
      expect(typeof isSidecarEstablished(status)).toBe("boolean");
      expect(typeof isBackendReachable(status)).toBe("boolean");
      expect(typeof isSidecarDisconnected(status)).toBe("boolean");
    }

    for (const status of ["pending", "running", "complete", "failed", "timed_out", "canceled", "superseded"] as const) {
      expect(isActiveScanStatus(status) !== isTerminalScanStatus(status)).toBe(true);
    }
    expect(isActiveScanStatus(undefined)).toBe(false);

    for (const kind of ["keyless", "keyed", "keyed_extra", "keyless_endpoint"] as const) {
      expect(webResearchKindRequiresCredential(kind)).toBe(kind === "keyed" || kind === "keyed_extra");
    }

    for (const section of Object.values(DEVICE_TO_MIRROR_SECTION)) {
      expect(isProjectSettingsMirrorSection(section)).toBe(true);
    }
    expect(isProjectSettingsMirrorSection("__unknown_section__")).toBe(false);

    for (const kind of [
      "image", "text", "document", "video", "reject",
      "path-file", "path-folder", "external-file", "external-folder",
      "artifact", "search-hit", "secret",
    ] as ComposerPendingKind[]) {
      expect(typeof isProjectedAttachmentKind(kind)).toBe("boolean");
      expect(typeof isReferenceKind(kind)).toBe("boolean");
    }

    expect(isStandingWatchAlertPaused({ state: "paused", state_reason: "consecutive_failures" })).toBe(true);
    expect(isStandingWatchAlertPaused({ state: "paused", state_reason: "target_unavailable" })).toBe(true);
    expect(isStandingWatchAlertPaused({ state: "paused", state_reason: "person" })).toBe(false);
    expect(isStandingWatchAlertPaused({ state: "enabled", state_reason: "consecutive_failures" })).toBe(false);

    for (const status of Object.keys(LEG_STATUS_META) as (keyof typeof LEG_STATUS_META)[]) {
      expect(LEG_STATUS_META[status].label.length).toBeGreaterThan(0);
    }
  });
});
