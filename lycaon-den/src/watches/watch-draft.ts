import { SCHEMA_BOUNDS, SCHEMA_CONSTANTS } from "../api/schema-bounds.generated.ts";
import type {
  CreateStandingWatchRequest, UpdateStandingWatchRequest, WatchGate,
} from "../api/types.ts";
import { STANDING_WATCH_TARGET_KIND, WATCH_CONDITION_KIND } from "../api/vocab.generated.ts";
import {
  countText, draftCondition, prepareConditions, wholeNumber, type ConditionDraft,
} from "./watch-conditions.ts";
import { isValidTimeZone } from "./watch-format.ts";
import type { StandingWatchEditorSeed } from "./watch-schedule-preview.ts";
import { scheduleKey, selectorKey } from "./watch-schedule-key.ts";
import { prepareSelector, type FieldProblem, type Folder } from "./watch-selectors.ts";

export type WatchDraft = {
  name: string;
  prompt: string;
  conditions: ConditionDraft[];
  gate: WatchGate | null;
  minGapMinutes: string;
  spendUsd: string;
  dailyRunCap: string;
  timeZone: string;
  targetKind: "new_chat" | "existing_chat";
  targetSessionId: string;
  workflowId: string;
  modelId: string;
  allowUnpriced: boolean;
  enable: boolean;
};

export function draftFromSeed(seed: StandingWatchEditorSeed): WatchDraft {
  return {
    name: seed.name,
    prompt: seed.prompt,
    conditions: seed.conditions.map(draftCondition),
    gate: seed.gate && { ...seed.gate, root_id: seed.gate.root_id || undefined },
    minGapMinutes: String(seed.minGapMinutes),
    spendUsd: String(seed.runSpendLimitNanoUsd / 1_000_000_000),
    dailyRunCap: String(seed.dailyRunCap),
    timeZone: seed.timeZone,
    targetKind: seed.targetKind,
    targetSessionId: seed.targetSessionId,
    workflowId: seed.targetKind === "existing_chat" ? SCHEMA_CONSTANTS.DefaultWorkflowId : seed.workflowId,
    modelId: seed.targetKind === "existing_chat" ? "" : seed.modelId,
    allowUnpriced: seed.allowUnpriced,
    enable: false,
  };
}

const {
  name: NAME, prompt: PROMPT, min_gap_minutes: GAP, daily_run_cap: CAP, run_spend_limit_nano_usd: SPEND,
} = SCHEMA_BOUNDS.CreateStandingWatchRequest;
export const NANO_USD_PER_CENT = 10_000_000;
const SPEND_CENTS = { min: Math.ceil(SPEND.minimum / NANO_USD_PER_CENT), max: Math.floor(SPEND.maximum / NANO_USD_PER_CENT) };
/** Bounds of the run limit fields; spend is in cents. */
export const RUN_LIMITS = { gap: GAP, cap: CAP, spendCents: SPEND_CENTS } as const;
const usd = (cents: number) => "$" + (cents / 100).toLocaleString("en-US", { minimumFractionDigits: 2 });

function spendCents(value: string) {
  const parts = /^(\d*)(?:\.(\d{1,2}))?$/.exec(value);
  if (!parts) return;
  const cents = Number(parts[1]) * 100 + Number((parts[2] ?? "").padEnd(2, "0"));
  if (cents >= SPEND_CENTS.min && cents <= SPEND_CENTS.max) return cents;
}

export function draftLimits(
  draft: WatchDraft,
  seed?: StandingWatchEditorSeed,
): { gap: number; cents: number; spendNanoUsd: number; cap: number } | FieldProblem {
  const gap = wholeNumber(draft.minGapMinutes, GAP.minimum, GAP.maximum);
  const unchangedSubCentSpend =
    seed?.mode === "edit" &&
    draft.spendUsd.trim() === String(seed.runSpendLimitNanoUsd / 1_000_000_000) &&
    seed.runSpendLimitNanoUsd >= SPEND.minimum &&
    seed.runSpendLimitNanoUsd <= SPEND.maximum;
  const cents = unchangedSubCentSpend
    ? seed.runSpendLimitNanoUsd / NANO_USD_PER_CENT
    : spendCents(draft.spendUsd);
  const spendNanoUsd = unchangedSubCentSpend
    ? seed.runSpendLimitNanoUsd
    : cents !== undefined
      ? cents * NANO_USD_PER_CENT
      : undefined;
  const cap = wholeNumber(draft.dailyRunCap, CAP.minimum, CAP.maximum);
  if (!gap) return { field: "gap", reason: `Enter ${countText(GAP.minimum)} to ${countText(GAP.maximum)} whole minutes.` } as const;
  if (cents === undefined || spendNanoUsd === undefined) return { field: "spend", reason: `Enter ${usd(SPEND_CENTS.min)} to ${usd(SPEND_CENTS.max)} in cents.` } as const;
  if (!cap) return { field: "cap", reason: `Enter ${countText(CAP.minimum)} to ${countText(CAP.maximum)} whole runs.` } as const;
  return { gap, cents, spendNanoUsd, cap };
}

export function usesFolders(draft: WatchDraft) {
  return !!draft.gate || draft.conditions.some(c => c.kind === WATCH_CONDITION_KIND.FILE_CHANGE || c.kind === WATCH_CONDITION_KIND.GIT_REF);
}

export function targetProblem(kind: WatchDraft["targetKind"], hasPrimaryRoot: boolean | undefined): FieldProblem | undefined {
  if (kind === "new_chat" && hasPrimaryRoot === false) {
    return { field: "target", reason: "Choose an existing chat or attach a primary folder to start new chats." };
  }
}

export function normalizeDraft(
  draft: WatchDraft,
  folders: readonly Folder[],
  workflows: readonly string[],
  hasPrimaryRoot: boolean | undefined,
  now: number,
  seed?: StandingWatchEditorSeed,
): CreateStandingWatchRequest | FieldProblem {
  const name = draft.name.trim();
  const nameLength = Array.from(name).length;
  if (nameLength < NAME.minLength || nameLength > NAME.maxLength) {
    return { field: "name", reason: `Enter a name of ${countText(NAME.minLength)} to ${countText(NAME.maxLength)} characters.` };
  }
  const prompt = draft.prompt.trim();
  const promptLength = Array.from(prompt).length;
  if (promptLength < PROMPT.minLength || promptLength > PROMPT.maxLength) {
    return { field: "prompt", reason: `Enter a prompt of ${countText(PROMPT.minLength)} to ${countText(PROMPT.maxLength)} characters.` };
  }
  const time_zone = draft.timeZone.trim();
  const inherited = seed?.mode === "edit"
    ? { conditions: seed.conditions, timeZone: seed.timeZone }
    : undefined;
  const conditions = prepareConditions(draft.conditions, time_zone, now, folders, inherited);
  if ("field" in conditions) return conditions;
  if (!isValidTimeZone(time_zone)) return { field: "zone", reason: "Enter an IANA time zone." };
  const limits = draftLimits(draft, seed);
  if ("field" in limits) return limits;
  const problem = targetProblem(draft.targetKind, hasPrimaryRoot);
  if (problem) return problem;
  const session_id = draft.targetSessionId.trim();
  const existing = draft.targetKind === "existing_chat";
  if (existing && !session_id) return { field: "session", reason: "Enter the existing chat’s session ID." };
  if (!existing && !workflows.includes(draft.workflowId)) {
    return { field: "workflow", reason: "Choose a registered workflow." };
  }
  if (draft.gate && conditions.some(c => c.kind !== WATCH_CONDITION_KIND.TIMER)) {
    return { field: "gate", reason: "Remove the gate or use only timer conditions." };
  }
  const gate = draft.gate && prepareSelector(draft.gate, folders, "gate");
  if (gate && "field" in gate) return gate;
  return {
    name, prompt, conditions, time_zone,
    ...(gate && { gate }),
    min_gap_minutes: limits.gap,
    run_spend_limit_nano_usd: limits.spendNanoUsd,
    daily_run_cap: limits.cap,
    allow_unpriced: draft.allowUnpriced,
    target: existing ? { kind: "existing_chat", session_id } : { kind: "new_chat" },
    ...(!existing && { workflow_id: draft.workflowId, model_id: draft.modelId.trim() }),
  };
}

function scheduleChanged(seed: StandingWatchEditorSeed, value: CreateStandingWatchRequest) {
  return seed.timeZone !== value.time_zone || scheduleKey(seed.conditions) !== scheduleKey(value.conditions);
}

export function editPatch(
  seed: StandingWatchEditorSeed,
  value: CreateStandingWatchRequest,
  revision: number,
  enable: boolean,
): UpdateStandingWatchRequest {
  const patch: UpdateStandingWatchRequest = { revision };
  if (value.name !== seed.name) patch.name = value.name;
  if (value.prompt !== seed.prompt) patch.prompt = value.prompt;
  if (value.time_zone !== seed.timeZone) patch.time_zone = value.time_zone;
  if (scheduleChanged(seed, value)) patch.conditions = value.conditions;
  if (selectorKey(seed.gate) !== selectorKey(value.gate)) {
    if (value.gate) patch.gate = value.gate;
    else patch.clear_gate = true;
  }
  if (value.min_gap_minutes !== seed.minGapMinutes) patch.min_gap_minutes = value.min_gap_minutes;
  if (value.run_spend_limit_nano_usd !== seed.runSpendLimitNanoUsd) patch.run_spend_limit_nano_usd = value.run_spend_limit_nano_usd;
  if (value.daily_run_cap !== seed.dailyRunCap) patch.daily_run_cap = value.daily_run_cap;
  if (value.allow_unpriced !== seed.allowUnpriced) patch.allow_unpriced = value.allow_unpriced;
  const target = value.target;
  if (target && (target.kind !== seed.targetKind || (target.session_id ?? "") !== seed.targetSessionId)) patch.target = target;
  if (target?.kind === STANDING_WATCH_TARGET_KIND.NEW_CHAT) {
    if (value.workflow_id !== seed.workflowId || target.kind !== seed.targetKind) patch.workflow_id = value.workflow_id;
    if (value.model_id !== seed.modelId || target.kind !== seed.targetKind) patch.model_id = value.model_id;
  }
  if (enable) patch.state = "enabled";
  return patch;
}
