import fs from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";
import { parse as parseYaml } from "yaml";
import * as vocab from "./vocab-groups.generated.ts";
import { CODE_SCAN_STATUS } from "./vocab.generated.ts";
import { isProjectedAttachmentKind, isReferenceKind, type ComposerPendingKind } from "../chat/composer/composer-attachments.ts";
import { isTerminalProgressStep } from "../chat/progress/progress-model.ts";
import { isWorkerTaskActive } from "../chat/session/session-activity.ts";
import { canCancelWorker } from "../chat/worker/workers-model.ts";
import { SCANNER_SLOTS, slotCandidates } from "../settings/extensions/scanners-catalog-model.ts";
import type { ScanCategory, SearchHitKind, WorkerTask, WorkflowRun } from "./types.ts";
import { TRANSCRIPT_ITEM_KIND_META, isTranscriptItemKind, type TranscriptItemKind } from "../chat/transcript/projection/transcript-item-model.ts";
import { ledgerStateIsAbsent } from "../lib/ledger-display.ts";
import { liveScanWantsListRefresh, scansWantLiveRefresh } from "../lib/scan-display.ts";
import { isBackendReachable, isSidecarDisconnected, isSidecarEstablished } from "../platform/connection/sidecar-status.ts";
import { SEARCH_HIT_KIND_META, normalizeSearchHitKind } from "../search/search-result-types.ts";
import { webResearchKindRequiresCredential } from "../settings/research/web-research-providers-model.ts";
import { DEVICE_TO_MIRROR_SECTION, isProjectSettingsMirrorSection } from "../settings/security/project-settings-overlay-copy.ts";
import { isStandingWatchAlertPaused } from "../watches/watches-store.ts";
import { LEG_STATUS_META } from "../workflow/workflow-explain-model.ts";
import { canArmCatalogWorkflow } from "../workflow/workflows-drawer-model.ts";

type DeclaredVocabYaml = {
  readonly name: string;
  readonly go_package?: string;
  readonly openapi?: boolean;
  readonly groups?: Readonly<Record<string, string>>;
  readonly values: readonly {
    readonly id: string;
    readonly groups?: readonly string[];
  }[];
};

type DeclaredGroupedVocab = {
  readonly name: string;
  readonly tableExport: string;
  readonly memberExport: string;
  readonly groups: readonly string[];
  readonly predicateExports: Readonly<Record<string, string>>;
  readonly values: Readonly<Record<string, readonly string[]>>;
};

const VOCAB_DIR = path.resolve(import.meta.dirname, "../../../docs/openapi/vocab");
const VOCAB_EXPORTS = vocab as Readonly<Record<string, unknown>>;

function toScreamingSnake(pascal: string): string {
  return pascal.replace(/([a-z0-9])([A-Z])/g, "$1_$2").toUpperCase();
}

function toPascal(identifier: string): string {
  return identifier
    .split(/[^a-zA-Z0-9]+/)
    .filter(Boolean)
    .map((segment) => segment[0]!.toUpperCase() + segment.slice(1))
    .join("");
}

function loadDeclaredGroupedVocabs(): readonly DeclaredGroupedVocab[] {
  const files = fs
    .readdirSync(VOCAB_DIR)
    .filter((file) => file.endsWith(".yaml"))
    .sort();
  expect(files.length, "docs/openapi/vocab should contain vocabulary YAML files").toBeGreaterThan(0);

  const declared: DeclaredGroupedVocab[] = [];
  for (const file of files) {
    const raw = fs.readFileSync(path.join(VOCAB_DIR, file), "utf8");
    const doc = parseYaml(raw) as DeclaredVocabYaml;
    const isWireVocab = !doc.go_package || doc.openapi === true;
    const groupNames = Object.keys(doc.groups ?? {}).sort();
    if (!isWireVocab || groupNames.length === 0) continue;

    const predicateExports: Record<string, string> = {};
    for (const group of groupNames) {
      predicateExports[group] = `is${doc.name}${toPascal(group)}`;
    }
    const values: Record<string, readonly string[]> = {};
    for (const entry of doc.values) {
      values[entry.id] = [...(entry.groups ?? [])].sort();
    }
    declared.push({
      name: doc.name,
      tableExport: `${toScreamingSnake(doc.name)}_GROUPS`,
      memberExport: `is${doc.name}`,
      groups: groupNames,
      predicateExports,
      values,
    });
  }
  return declared;
}

describe("generated vocabulary groupings", () => {
  it("offers each catalog scanner in its declared slot and preserves empty slots in display order", () => {
    const doc = parseYaml(fs.readFileSync(path.join(VOCAB_DIR, "ScanCategory.yaml"), "utf8")) as DeclaredVocabYaml;
    const slots = doc.values.filter(({ groups }) => groups?.includes("slot")).map(({ id }) => id);
    expect(slots.length).toBeGreaterThan(0);
    expect(SCANNER_SLOTS).toEqual(slots);
    const catalog = doc.values.map(({ id }) => ({
      id,
      label: id,
      binary: id,
      binary_found: false,
      categories: [id as ScanCategory],
      added: false,
    }));
    for (const slot of SCANNER_SLOTS) {
      expect(slotCandidates(slot, [], catalog).map(({ id }) => id)).toEqual([slot]);
    }
  });

  it("derives all grouped vocabularies from docs/openapi/vocab and verifies bidirectional membership", () => {
    const declared = loadDeclaredGroupedVocabs();
    expect(declared.length, "at least one grouped vocabulary should be declared").toBeGreaterThan(0);

    // Bidirectional parity between declared grouped vocabularies and generated exports.
    const expectedTableExports = declared.map((item) => item.tableExport).sort();
    const actualTableExports = Object.keys(VOCAB_EXPORTS)
      .filter((key) => key.endsWith("_GROUPS"))
      .sort();
    expect(actualTableExports).toEqual(expectedTableExports);

    const expectedFunctionExports = declared
      .flatMap((item) => [item.memberExport, ...Object.values(item.predicateExports)])
      .sort();
    const actualFunctionExports = Object.keys(VOCAB_EXPORTS)
      .filter((key) => typeof VOCAB_EXPORTS[key] === "function")
      .sort();
    expect(actualFunctionExports).toEqual(expectedFunctionExports);

    for (const item of declared) {
      const table = VOCAB_EXPORTS[item.tableExport] as Readonly<Record<string, readonly string[]>>;
      const isMember = VOCAB_EXPORTS[item.memberExport] as (value: string | undefined) => boolean;

      const declaredIds = Object.keys(item.values).sort();
      const generatedIds = Object.keys(table).sort();
      expect(generatedIds, `${item.name} generated value keys`).toEqual(declaredIds);
      expect(declaredIds.length, `${item.name} should declare values`).toBeGreaterThan(0);

      for (const value of declaredIds) {
        expect(isMember(value), `${item.name}: ${value} isMember`).toBe(true);
        const expectedGroups = item.values[value]!;
        const actualGroups = [...table[value]!].sort();
        expect(actualGroups, `${item.name}.${value} groups`).toEqual(expectedGroups);

        for (const group of item.groups) {
          const predicate = VOCAB_EXPORTS[item.predicateExports[group]!] as (
            value: string | undefined,
          ) => boolean;
          expect(predicate(value), `${item.name}.${group}(${value})`).toBe(
            expectedGroups.includes(group),
          );
        }
      }

      for (const unknown of [
        undefined,
        "",
        "__undeclared_vocab_value__",
        "toString",
        "constructor",
        "__proto__",
      ]) {
        expect(isMember(unknown), `${item.name}: unknown ${String(unknown)}`).toBe(false);
        for (const group of item.groups) {
          const predicate = VOCAB_EXPORTS[item.predicateExports[group]!] as (
            value: string | undefined,
          ) => boolean;
          expect(predicate(unknown), `${item.name}.${group}(${String(unknown)})`).toBe(false);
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
      expect(canArmCatalogWorkflow({ status } as WorkflowRun)).toBe(vocab.isWorkflowRunStatusTerminal(status));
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

    for (const status of ["connected", "connecting", "reconnecting", "disconnected"] as const) {
      expect(typeof isSidecarEstablished(status)).toBe("boolean");
      expect(typeof isBackendReachable(status)).toBe("boolean");
      expect(typeof isSidecarDisconnected(status)).toBe("boolean");
    }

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
