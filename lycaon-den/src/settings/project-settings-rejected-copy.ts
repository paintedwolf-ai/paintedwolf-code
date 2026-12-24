import type { ProjectSettingsRejectedRow } from "../api/types.ts";
import { PROJECT_SETTINGS_REJECT_CODE } from "../api/vocab.generated.ts";

export const PROJECT_SETTINGS_REJECTED_COPY = {
  heading: "Not applied in this project",
  limits:
    "This project's limits.yaml could not be applied, so model calls in this project are refused until it is fixed. Fix the file to change this project's limits here.",
  limitsDeviceOnly:
    "This project's limits.yaml sets limits that only the device can hold, so they are ignored here; its spend guardrail still applies. Remove them from the file to change this project's guardrails here.",
  verify:
    "This project's verify.yaml could not be applied, so no test command is declared. Fix the file to set one here.",
  review:
    "This project's review.yaml could not be applied, so every edit asks for review until it is fixed. Fix the file to change this project's review paths here.",
} as const;

/** What applies when a project's limits.yaml was not fully applied, by why. */
export function limitsRejectedConsequence(rows: readonly ProjectSettingsRejectedRow[]): string {
  return rows.some((row) => row.code === PROJECT_SETTINGS_REJECT_CODE.PROJECT_UNREADABLE)
    ? PROJECT_SETTINGS_REJECTED_COPY.limits
    : PROJECT_SETTINGS_REJECTED_COPY.limitsDeviceOnly;
}
