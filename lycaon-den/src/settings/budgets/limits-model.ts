import type { SettingsLimitsPatch, SettingsLimitsResponse } from "../../api/types.ts";

/** Only explicit field edits belong in a PATCH; effective inherited values stay at the host. */
export function changedLimitsFields(limits: SettingsLimitsResponse, edits: SettingsLimitsPatch): SettingsLimitsPatch {
  return Object.fromEntries(Object.entries(edits).filter(([key, value]) =>
    value !== undefined && (value === null || value !== limits[key as keyof SettingsLimitsPatch])));
}
