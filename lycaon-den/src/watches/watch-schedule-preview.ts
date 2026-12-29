import { SCHEMA_CONSTANTS } from "../api/schema-bounds.generated.ts";
import { WATCH_CONDITION_KIND } from "../api/vocab.generated.ts";
import type { AgentWatch, StandingWatch, WatchCondition, WatchGate } from "../api/types.ts";
import {
  DEFAULT_DAILY_RUN_CAP, DEFAULT_MIN_GAP_MINUTES, DEFAULT_RUN_SPEND_LIMIT_NANO_USD, WEEKDAYS,
  isValidTimeZone, viewerTimeZone,
} from "./watch-format.ts";
import { getLocalParts, resolveLocalMinuteInZone, resolveWatchInstant } from "./watch-instant.ts";
import { scheduleKey } from "./watch-schedule-key.ts";
import { watchTimerSchedule } from "./watch-timer-schedule.ts";

export function formatRunInTimeZone(ms: number, timeZone: string): string {
  const tz = isValidTimeZone(timeZone) ? timeZone.trim() : "UTC";
  return new Intl.DateTimeFormat(undefined, {
    timeZone: tz,
    weekday: "short",
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  }).format(new Date(ms));
}

function calendarMatchesWeekday(
  days: readonly string[],
  weekday: string,
): boolean {
  if (days.includes("every_day")) return true;
  if (days.includes("weekdays")) {
    return (
      weekday !== "saturday" &&
      weekday !== "sunday" &&
      (WEEKDAYS as readonly string[]).includes(weekday)
    );
  }
  return days.includes(weekday);
}

/** Computes the next `count` timer occurrences strictly after `nowMs` in `timeZone`. */
export function previewNextRuns(
  conditions: readonly WatchCondition[],
  timeZone: string,
  anchorMs: number,
  nowMs: number,
  count = 3,
): number[] {
  if (!isValidTimeZone(timeZone) || count < 1) return [];
  const tz = timeZone.trim();
  const candidates: number[] = [];

  for (const cond of conditions) {
    if (cond.kind !== WATCH_CONDITION_KIND.TIMER) continue;
    const schedule = watchTimerSchedule(cond);
    if (schedule.mode === "at") {
      const ts = resolveWatchInstant(schedule.at, tz);
      if (ts !== undefined && ts > nowMs) candidates.push(ts);
    } else if (schedule.mode === "every" && schedule.everyMinutes >= 15) {
      const stepMs = schedule.everyMinutes * 60_000;
      const base = Number.isFinite(anchorMs) && anchorMs > 0 ? anchorMs : nowMs;
      const elapsed = Math.max(0, nowMs - base);
      const firstIndex = Math.floor(elapsed / stepMs) + 1;
      for (let i = 0; i < count; i += 1) {
        candidates.push(base + (firstIndex + i) * stepMs);
      }
    } else if (schedule.mode === "calendar" && schedule.calendar.times.length > 0) {
      const parsedTimes = schedule.calendar.times
        .map((t) => /^(\d{2}):(\d{2})$/.exec(t.trim()))
        .filter((m): m is RegExpExecArray => m !== null)
        .map((m) => ({ hour: Number(m[1]), minute: Number(m[2]) }))
        .filter((t) => t.hour >= 0 && t.hour <= 23 && t.minute >= 0 && t.minute <= 59)
        .sort((a, b) => a.hour * 60 + a.minute - (b.hour * 60 + b.minute));
      if (parsedTimes.length === 0) continue;
      const startParts = getLocalParts(nowMs, tz);
      const found = new Set<number>();
      for (let dayOffset = 0; dayOffset <= count * 7 && found.size < count; dayOffset += 1) {
        const probeDate = new Date(
          Date.UTC(startParts.year, startParts.month - 1, startParts.day + dayOffset, 12, 0, 0),
        );
        const dayParts = getLocalParts(probeDate.getTime(), "UTC");
        if (!calendarMatchesWeekday(schedule.calendar.days, dayParts.weekday)) {
          continue;
        }
        for (const t of parsedTimes) {
          const ts = resolveLocalMinuteInZone(
            dayParts.year,
            dayParts.month,
            dayParts.day,
            t.hour,
            t.minute,
            tz,
          );
          if (ts > nowMs) {
            candidates.push(ts);
            found.add(ts);
            if (found.size >= count) break;
          }
        }
      }
    }
  }

  candidates.sort((a, b) => a - b);
  const deduped: number[] = [];
  for (const ts of candidates) {
    if (deduped.length === 0 || deduped[deduped.length - 1] !== ts) {
      deduped.push(ts);
      if (deduped.length >= count) break;
    }
  }
  return deduped;
}

type StandingWatchChangedField = "name" | "schedule" | "prompt";

export type StandingWatchEditorSeed = {
  mode: "create" | "edit" | "keep";
  watchId?: string;
  revision?: number;
  keepSource?: { sessionId: string; handle: string };
  name: string;
  prompt: string;
  conditions: WatchCondition[];
  gate: WatchGate | null;
  minGapMinutes: number;
  targetKind: "new_chat" | "existing_chat";
  targetSessionId: string;
  workflowId: string;
  modelId: string;
  runSpendLimitNanoUsd: number;
  allowUnpriced: boolean;
  dailyRunCap: number;
  timeZone: string;
  enableDisabledTakeover?: boolean;
  convertedRelativeDelay?: boolean;
  changedFields: ReadonlySet<StandingWatchChangedField>;
};

function convertAgentConditionForStanding(
  cond: WatchCondition,
  opts: { repeat: boolean; baseMs: number; nowMs: number },
): WatchCondition {
  if (cond.kind !== WATCH_CONDITION_KIND.TIMER) return { ...cond };
  if (cond.delay_ms != null && cond.delay_ms > 0) {
    if (opts.repeat) {
      const mins = Math.min(10_080, Math.max(15, Math.ceil(cond.delay_ms / 60_000)));
      return { kind: "timer", every_minutes: mins };
    }
    const dueMs = Math.max(opts.baseMs + cond.delay_ms, opts.nowMs + 60_000);
    // A wall minute in the later half of a fall-back fold would lose an hour.
    const at = new Date(Math.ceil(dueMs / 60_000) * 60_000).toISOString().replace(".000Z", "Z");
    return { kind: "timer", at };
  }
  return {
    ...cond,
    ...(cond.calendar
      ? {
          calendar: {
            days: [...cond.calendar.days],
            times: [...cond.calendar.times],
          },
        }
      : {}),
  };
}

function computeDraftChangedFields(
  draft: NonNullable<AgentWatch["standing_draft"]>,
  convertedConditions: readonly WatchCondition[],
  existing: StandingWatch,
): StandingWatchChangedField[] {
  const out: StandingWatchChangedField[] = [];
  if (draft.name.trim() !== existing.name.trim()) out.push("name");
  if (scheduleKey(convertedConditions) !== scheduleKey(existing.conditions)) {
    out.push("schedule");
  }
  if (draft.prompt.trim() !== existing.prompt.trim()) out.push("prompt");
  return out;
}

export function createBlankEditorSeed(): StandingWatchEditorSeed {
  return {
    mode: "create",
    name: "",
    prompt: "",
    conditions: [{ kind: "timer", every_minutes: 60 }],
    gate: null,
    minGapMinutes: DEFAULT_MIN_GAP_MINUTES,
    targetKind: "new_chat",
    targetSessionId: "",
    workflowId: SCHEMA_CONSTANTS.DefaultWorkflowId,
    modelId: "",
    runSpendLimitNanoUsd: DEFAULT_RUN_SPEND_LIMIT_NANO_USD,
    allowUnpriced: false,
    dailyRunCap: DEFAULT_DAILY_RUN_CAP,
    timeZone: viewerTimeZone(),
    changedFields: new Set(),
  };
}

export function seedFromExistingStandingWatch(
  w: StandingWatch,
): StandingWatchEditorSeed {
  return {
    mode: "edit",
    watchId: w.watch_id,
    revision: w.revision,
    name: w.name,
    prompt: w.prompt,
    conditions: w.conditions.map((c) => ({ ...c })),
    gate: w.gate ? { ...w.gate } : null,
    minGapMinutes: w.min_gap_minutes,
    targetKind: w.target.kind,
    targetSessionId: w.target.session_id ?? "",
    workflowId: w.workflow_id,
    modelId: w.model_id,
    runSpendLimitNanoUsd: w.run_spend_limit_nano_usd,
    allowUnpriced: w.allow_unpriced,
    dailyRunCap: w.daily_run_cap,
    timeZone: w.time_zone,
    enableDisabledTakeover: w.state === "disabled",
    changedFields: new Set(),
  };
}

export function buildEditorSeedFromAgentWatch(
  watch: AgentWatch,
  existingReplaced: StandingWatch | undefined,
  nowMs: number,
): StandingWatchEditorSeed {
  const draft = watch.standing_draft;
  const basis = existingReplaced && draft?.replaces ? existingReplaced : undefined;
  const seed = basis ? seedFromExistingStandingWatch(basis) : createBlankEditorSeed();
  const zones = new Set(watch.conditions.flatMap(c => c.kind === WATCH_CONDITION_KIND.TIMER && c.time_zone ? [c.time_zone] : []));
  const timeZone = zones.size > 1 ? "" : basis?.time_zone ?? [...zones][0] ?? seed.timeZone;
  const created = Date.parse(watch.created_at);
  const baseMs = Number.isNaN(created) ? nowMs : created;
  const conditions = watch.conditions.map(c =>
    convertAgentConditionForStanding(c, { repeat: watch.repeat, baseMs, nowMs }),
  );
  const convertedRelativeDelay = !watch.repeat && watch.conditions.some(
    (c) => c.kind === WATCH_CONDITION_KIND.TIMER && c.delay_ms != null && c.delay_ms > 0,
  );
  return {
    ...seed, mode: "keep",
    keepSource: { sessionId: watch.session_id, handle: watch.handle },
    name: draft?.name ?? "",
    prompt: draft?.prompt ?? "",
    conditions, timeZone,
    ...(convertedRelativeDelay ? { convertedRelativeDelay: true } : {}),
    changedFields: new Set(basis && draft ? computeDraftChangedFields(draft, conditions, basis) : []),
  };
}
