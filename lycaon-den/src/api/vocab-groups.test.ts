import { describe, expect, it } from "vitest";
import * as vocab from "./vocab-groups.generated.ts";
import { CODE_SCAN_STATUS } from "./vocab.generated.ts";
import { isTerminalProgressStep } from "../chat/progress/progress-model.ts";
import { isWorkerTaskActive } from "../chat/session/session-activity.ts";
import { canCancelWorker } from "../chat/worker/workers-model.ts";
import { SCANNER_SLOTS, slotCandidates } from "../settings/extensions/scanners-catalog-model.ts";
import type { ScanCategory, SearchHitKind, WorkerTask, WorkflowRun } from "./types.ts";
import { TRANSCRIPT_ITEM_KIND_META, isTranscriptItemKind, type TranscriptItemKind } from "../chat/transcript/projection/transcript-item-model.ts";
import { ledgerStateIsAbsent } from "../lib/ledger-display.ts";
import { liveScanWantsListRefresh, scansWantLiveRefresh } from "../lib/scan-display.ts";
import { SEARCH_HIT_KIND_META, normalizeSearchHitKind } from "../search/search-result-types.ts";
import { DEVICE_TO_MIRROR_SECTION, isProjectSettingsMirrorSection } from "../settings/security/project-settings-overlay-copy.ts";
import { isStandingWatchAlertPaused } from "../watches/watches-store.ts";
import { canArmCatalogWorkflow } from "../workflow/workflows-drawer-model.ts";

describe("generated vocabulary groupings", () => {
  it("offers each catalog scanner in its declared slot and preserves empty slots in display order", () => {
    const categories = Object.keys(vocab.SCAN_CATEGORY_GROUPS) as ScanCategory[];
    const slots = categories.filter((category) => vocab.isScanCategorySlot(category));
    expect(slots.length).toBeGreaterThan(0);
    expect(SCANNER_SLOTS).toEqual(slots);
    const catalog = categories.map((id) => ({
      id,
      label: id,
      binary: id,
      binary_found: false,
      categories: [id],
      added: false,
    }));
    for (const slot of SCANNER_SLOTS) {
      expect(slotCandidates(slot, [], catalog).map(({ id }) => id)).toEqual([slot]);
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
      expect(canArmCatalogWorkflow({ status } as WorkflowRun)).toBe(vocab.isWorkflowRunStatusTerminal(status));
    }

    for (const status of Object.keys(vocab.CHECKPOINT_STATUS_GROUPS) as (keyof typeof vocab.CHECKPOINT_STATUS_GROUPS)[]) {
      expect(vocab.isCheckpointStatusOpen(status)).not.toBe(vocab.isCheckpointStatusTerminal(status));
    }
    for (const unknown of [undefined, "", "__unknown_status__"]) {
      expect(vocab.isCheckpointStatusOpen(unknown)).toBe(false);
      expect(vocab.isCheckpointStatusTerminal(unknown)).toBe(false);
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
      expect(vocab.isSearchHitKind(kind)).toBe(true);
      expect(normalizeSearchHitKind(` ${kind.toUpperCase()} `)).toBe(kind);
    }
    expect(normalizeSearchHitKind("__unknown_hit__")).toBeUndefined();

    const statuses = Object.values(CODE_SCAN_STATUS);
    expect(statuses.length).toBeGreaterThan(0);
    for (const status of statuses) {
      const active = vocab.isCodeScanStatusActive(status);
      const terminal = vocab.isCodeScanStatusTerminal(status);
      expect(active).not.toBe(terminal);
      expect(scansWantLiveRefresh([], {
        scan_id: "current", status, categories: [], findings_count: 0, long_running: false,
      })).toBe(active);
      expect(liveScanWantsListRefresh(true, true, status)).toBe(terminal);
      expect(liveScanWantsListRefresh(true, false, status)).toBe(false);
      expect(liveScanWantsListRefresh(false, false, status)).toBe(true);
    }

    for (const section of Object.values(DEVICE_TO_MIRROR_SECTION)) {
      expect(isProjectSettingsMirrorSection(section)).toBe(true);
    }
    expect(isProjectSettingsMirrorSection("__unknown_section__")).toBe(false);

    expect(isStandingWatchAlertPaused({ state: "paused", state_reason: "consecutive_failures" })).toBe(true);
    expect(isStandingWatchAlertPaused({ state: "paused", state_reason: "target_unavailable" })).toBe(true);
    expect(isStandingWatchAlertPaused({ state: "paused", state_reason: "person" })).toBe(false);
    expect(isStandingWatchAlertPaused({ state: "enabled", state_reason: "consecutive_failures" })).toBe(false);
  });
});
