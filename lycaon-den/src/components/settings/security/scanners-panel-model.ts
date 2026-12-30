import { SCAN_CATEGORY } from "../../../api/vocab.generated.ts";
import type { CreateCustomScannerRequest } from "../../../api/types.ts";
import type { SettingId } from "../../../settings/settings-registry.ts";
import type { ScannerSlot } from "../../../settings/extensions/scanners-catalog-model.ts";

export type CustomScannerForm = {
  id: string;
  engine: string;
  scope_kind: CreateCustomScannerRequest["scope_kind"];
  command: string[];
  output_parser: CreateCustomScannerRequest["output_parser"];
  categories: CreateCustomScannerRequest["categories"];
  label: string;
  runtime: {
    soft_limit_sec: number;
    hard_limit_sec: number;
    cpu_units: number;
    parallelism: number;
  };
};

export const DEFAULT_SCAN_RUNTIME_FORM = {
  soft_limit_sec: 900,
  hard_limit_sec: 0,
  cpu_units: 1,
  parallelism: 1,
};

export const SCANNER_SLOT_SETTINGS: Record<ScannerSlot, SettingId> = {
  [SCAN_CATEGORY.SAST]: "scanner-sast",
  [SCAN_CATEGORY.SCA]: "scanner-sca",
  [SCAN_CATEGORY.SECRET]: "scanner-secret",
};

export function emptyCustomDraft(): CustomScannerForm {
  return {
    id: "",
    engine: "",
    scope_kind: "source_driver",
    command: [],
    output_parser: "sarif",
    categories: ["sast"],
    label: "",
    runtime: { ...DEFAULT_SCAN_RUNTIME_FORM },
  };
}

export function scannerScopeKind(slot: ScannerSlot): CreateCustomScannerRequest["scope_kind"] {
  switch (slot) {
    case "sast":
      return "source_driver";
    case "sca":
      return "dependencies";
    case "secret":
      return "secrets";
  }
}
