import { SCAN_CATEGORY } from "../../api/vocab.generated.ts";
import type { ScannerCatalogEntry, ScannerSummary } from "../../api/types.ts";
import type { VocabGroupMembers } from "../../api/vocab-group.ts";
import { type SCAN_CATEGORY_GROUPS, isScanCategorySlot } from "../../api/vocab-groups.generated.ts";

export type ScannerSlot = VocabGroupMembers<typeof SCAN_CATEGORY_GROUPS, "slot">;

/** Match the host's slot order and selection contract. */
export const SCANNER_SLOTS = Object.values(SCAN_CATEGORY).filter(
  (category): category is ScannerSlot => isScanCategorySlot(category),
);

/**
 * The slot a scanner competes for: its first category that is not the generic
 * "security" tag, which nearly every security scanner carries.
 */
function primaryCategory(categories: readonly string[]): string {
  for (const category of categories) {
    if (category && category !== SCAN_CATEGORY.SECURITY) return category;
  }
  return "";
}

const SLOT_JOBS: Record<ScannerSlot, string> = {
  [SCAN_CATEGORY.SAST]: "code scanner",
  [SCAN_CATEGORY.SCA]: "dependency scanner",
  [SCAN_CATEGORY.SECRET]: "secret scanner",
};

function slotJob(categories: readonly string[]): string | undefined {
  const category = primaryCategory(categories);
  const slot = SCANNER_SLOTS.find((value) => value === category);
  return slot && SLOT_JOBS[slot];
}

type NamedScanner = { id: string; label?: string; categories?: readonly string[] };

function catalogLabel(scanner: NamedScanner): string {
  return scanner.label?.trim() || scanner.id;
}

/**
 * Names a scanner by the job it does. An engine name reads only beside the job
 * it fills, so Settings shows catalog labels and every other surface shows this.
 * A scanner outside the three jobs keeps its catalog label.
 */
export function scannerJobLabel(scanner: NamedScanner): string {
  const job = slotJob(scanner.categories ?? []);
  return job ? job.charAt(0).toUpperCase() + job.slice(1) : catalogLabel(scanner);
}

/** The same name inside a sentence: "the code scanner". */
export function scannerJobPhrase(scanner: NamedScanner): string {
  const job = slotJob(scanner.categories ?? []);
  return job ? `the ${job}` : catalogLabel(scanner);
}

export function scannerMissingBinary(scanner: ScannerSummary): boolean {
  return scanner.issues?.includes("binary_missing") ?? false;
}

/** A scanner is ours (shipped) rather than a tool the user installed. */
function isBuiltIn(scanner: ScannerSummary): boolean {
  return scanner.driver === "library" || scanner.driver === "bundled";
}

export type SlotCandidate = {
  id: string;
  label: string;
  /** Engine and rule source behind this option. */
  description: string;
  /** Present once the scanner is in the user's catalog. */
  scanner?: ScannerSummary;
  /** Present when we know how to drive this tool but it may not be added yet. */
  known?: ScannerCatalogEntry;
  builtIn: boolean;
  current: boolean;
  /** Selectable only when the tool can actually run here. */
  installed: boolean;
};

/**
 * Everything that could take one slot: installed scanners first (ours leading),
 * then known tools the user has not added. Not-installed rows stay visible so
 * the picker answers "what else could go here", not just "what is here".
 */
export function slotCandidates(
  slot: ScannerSlot,
  scanners: readonly ScannerSummary[],
  known: readonly ScannerCatalogEntry[],
): SlotCandidate[] {
  const out: SlotCandidate[] = [];
  const allConfiguredIds = new Set(scanners.map((scanner) => scanner.id));

  for (const scanner of scanners) {
    if (primaryCategory(scanner.categories) !== slot) continue;
    const entry = known.find(
      (k) => k.id === scanner.id && primaryCategory(k.categories) === slot,
    );
    out.push({
      id: scanner.id,
      label: scanner.label?.trim() || scanner.id,
      description: scanner.description?.trim() || entry?.hint?.trim() || "",
      scanner,
      known: entry,
      builtIn: isBuiltIn(scanner),
      current: scanner.enabled,
      installed: isBuiltIn(scanner) || !scannerMissingBinary(scanner),
    });
  }

  for (const entry of known) {
    if (allConfiguredIds.has(entry.id)) continue;
    if (primaryCategory(entry.categories) !== slot) continue;
    out.push({
      id: entry.id,
      label: entry.label,
      description: entry.hint?.trim() || "",
      known: entry,
      builtIn: false,
      current: false,
      installed: entry.binary_found,
    });
  }

  return out.sort((a, b) => Number(b.builtIn) - Number(a.builtIn));
}
