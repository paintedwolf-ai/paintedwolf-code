import { SCHEMA_BOUNDS } from "../api/schema-bounds.generated.ts";
import type { WatchCondition } from "../api/types.ts";
import { WATCH_CONDITION_KIND } from "../api/vocab.generated.ts";
import { isValidTimeZone, type Day } from "./watch-format.ts";
import { resolveWatchInstant } from "./watch-instant.ts";
import { scheduleKey } from "./watch-schedule-key.ts";
import { prepareSelector, type FieldProblem, type Folder } from "./watch-selectors.ts";

export type ConditionDraft = Omit<WatchCondition, "every_minutes" | "calendar"> & {
  id: number;
  every_minutes?: string;
  calendar?: { days: Day[]; times: string };
};

export function draftCondition(condition: WatchCondition, id: number): ConditionDraft {
  const { every_minutes, calendar, ...other } = condition;
  return {
    id, ...other,
    ...(other.root_id === "" ? { root_id: undefined } : {}),
    ...(every_minutes != null ? { every_minutes: String(every_minutes) } : {}),
    ...(calendar ? { calendar: { days: [...calendar.days], times: calendar.times.join(", ") } } : {}),
  };
}

const { conditions: CONDITIONS } = SCHEMA_BOUNDS.CreateStandingWatchRequest;
/** Interval bounds of a timer condition. */
export const { every_minutes: EVERY_MINUTES } = SCHEMA_BOUNDS.WatchCondition;
const { days: DAYS, times: TIMES } = SCHEMA_BOUNDS.WatchCalendarSchedule;

/** Most conditions one watch may hold. */
export const MAX_CONDITIONS = CONDITIONS.maxItems;

/** A count for copy, with thousands separators. */
export function countText(n: number) {
  return n.toLocaleString("en-US");
}

export function wholeNumber(value: string, min: number, max: number) {
  const n = Number(value);
  return /^\d+$/.test(value) && n >= min && n <= max ? n : undefined;
}

function inheritedScheduleStillLive(
  conditions: readonly WatchCondition[],
  zone: string,
  nextMinuteMs: number,
): boolean {
  for (const condition of conditions) {
    if (condition.kind !== WATCH_CONDITION_KIND.TIMER) return true;
    if (condition.every_minutes !== undefined || condition.calendar !== undefined) return true;
    if (condition.at !== undefined) {
      const when = resolveWatchInstant(condition.at.trim(), zone);
      if (when !== undefined && when >= nextMinuteMs) return true;
    }
  }
  return false;
}

export function prepareConditions(
  rows: readonly ConditionDraft[],
  zone: string,
  now: number,
  folders: readonly Folder[],
  inherited?: { readonly conditions: readonly WatchCondition[]; readonly timeZone: string },
): WatchCondition[] | FieldProblem {
  if (rows.length < CONDITIONS.minItems || rows.length > CONDITIONS.maxItems) {
    return { field: "conditions", reason: `Use ${countText(CONDITIONS.minItems)} to ${countText(CONDITIONS.maxItems)} conditions.` };
  }
  const nextMinuteMs = Math.floor(now / 60_000) * 60_000 + 60_000;
  let firstElapsedAtPrefix: string | undefined;
  const conditions: WatchCondition[] = [];
  for (const row of rows) {
    const prefix = "condition-" + row.id;
    if (row.kind === WATCH_CONDITION_KIND.GIT_REF || row.kind === WATCH_CONDITION_KIND.FILE_CHANGE) {
      const selector = prepareSelector({ ...row, kind: row.kind }, folders, prefix);
      if ("field" in selector) return selector;
      conditions.push(selector);
      continue;
    }
    if (row.kind !== WATCH_CONDITION_KIND.TIMER) return { field: prefix + "-kind", reason: "Choose a supported condition." };
    const { every_minutes, at, calendar } = row;
    if ([every_minutes, at, calendar].filter(value => value !== undefined).length !== 1 || row.delay_ms != null) {
      return { field: prefix + "-mode", reason: "Choose exactly one timer schedule." };
    }
    if (every_minutes !== undefined) {
      const minutes = wholeNumber(every_minutes, EVERY_MINUTES.minimum, EVERY_MINUTES.maximum);
      if (!minutes) {
        return {
          field: prefix + "-minutes",
          reason: `Enter ${countText(EVERY_MINUTES.minimum)} to ${countText(EVERY_MINUTES.maximum)} whole minutes.`,
        };
      }
      conditions.push({ kind: "timer", every_minutes: minutes });
    } else if (at !== undefined) {
      if (!isValidTimeZone(zone)) return { field: "zone", reason: "Enter an IANA time zone." };
      const when = resolveWatchInstant(at.trim(), zone);
      if (when === undefined) {
        return { field: prefix + "-at", reason: "Choose a real date and time at or after the next minute." };
      }
      if (when < nextMinuteMs) {
        if (!inherited || zone !== inherited.timeZone) {
          return { field: prefix + "-at", reason: "Choose a real date and time at or after the next minute." };
        }
        firstElapsedAtPrefix ??= prefix;
      }
      conditions.push({ kind: "timer", at: at.trim() });
    } else if (calendar) {
      const days = calendar.days;
      const times = calendar.times.split(",").map(time => time.trim());
      if (days.length < DAYS.minItems || days.length > DAYS.maxItems || new Set(days).size !== days.length ||
          (days.length > 1 && (days.includes("weekdays") || days.includes("every_day")))) {
        return {
          field: prefix + "-days",
          reason: `Choose a preset or ${countText(DAYS.minItems)} to ${countText(DAYS.maxItems)} different days.`,
        };
      }
      if (times.length < TIMES.minItems || times.length > TIMES.maxItems || new Set(times).size !== times.length ||
          times.some(time => !/^(?:[01]\d|2[0-3]):[0-5]\d$/.test(time))) {
        return {
          field: prefix + "-times",
          reason: `Enter ${countText(TIMES.minItems)} to ${countText(TIMES.maxItems)} different times in HH:MM format.`,
        };
      }
      conditions.push({ kind: "timer", calendar: { days: [...days], times } });
    }
  }
  if (firstElapsedAtPrefix !== undefined) {
    const unchanged = inherited !== undefined &&
      zone === inherited.timeZone &&
      scheduleKey(conditions) === scheduleKey(inherited.conditions) &&
      inheritedScheduleStillLive(inherited.conditions, zone, nextMinuteMs);
    if (!unchanged) {
      return {
        field: firstElapsedAtPrefix + "-at",
        reason: "Choose a real date and time at or after the next minute.",
      };
    }
  }
  return conditions;
}
