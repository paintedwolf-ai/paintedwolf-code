import type { WatchCalendarSchedule, WatchCondition } from "../api/types.ts";
import { isValidTimeZone } from "./watch-format.ts";
import { resolveWatchInstant } from "./watch-instant.ts";
import { prepareSelector, type FieldProblem, type Folder } from "./watch-selectors.ts";

export type Day = WatchCalendarSchedule["days"][number];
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

export function wholeNumber(value: string, min: number, max: number) {
  const n = Number(value);
  return /^\d+$/.test(value) && n >= min && n <= max ? n : undefined;
}

export function prepareConditions(
  rows: readonly ConditionDraft[],
  zone: string,
  now: number,
  folders: readonly Folder[],
): WatchCondition[] | FieldProblem {
  if (!rows.length || rows.length > 8) return { field: "conditions", reason: "Use one to eight conditions." };
  const conditions: WatchCondition[] = [];
  for (const row of rows) {
    const prefix = "condition-" + row.id;
    if (row.kind === "git_ref" || row.kind === "file_change") {
      const selector = prepareSelector({ ...row, kind: row.kind }, folders, prefix);
      if ("field" in selector) return selector;
      conditions.push(selector);
      continue;
    }
    if (row.kind !== "timer") return { field: prefix + "-kind", reason: "Choose a supported condition." };
    const { every_minutes, at, calendar } = row;
    if ([every_minutes, at, calendar].filter(value => value !== undefined).length !== 1 || row.delay_ms != null) {
      return { field: prefix + "-mode", reason: "Choose exactly one timer schedule." };
    }
    if (every_minutes !== undefined) {
      const minutes = wholeNumber(every_minutes, 15, 10080);
      if (!minutes) return { field: prefix + "-minutes", reason: "Enter 15 to 10,080 whole minutes." };
      conditions.push({ kind: "timer", every_minutes: minutes });
    } else if (at !== undefined) {
      if (!isValidTimeZone(zone)) return { field: "zone", reason: "Enter an IANA time zone." };
      const when = resolveWatchInstant(at.trim(), zone);
      if (when === undefined || when < Math.floor(now / 60_000) * 60_000 + 60_000) {
        return { field: prefix + "-at", reason: "Choose a real date and time at or after the next minute." };
      }
      conditions.push({ kind: "timer", at: at.trim() });
    } else if (calendar) {
      const days = calendar.days;
      const times = calendar.times.split(",").map(time => time.trim());
      if (!days.length || days.length > 7 || new Set(days).size !== days.length ||
          (days.length > 1 && (days.includes("weekdays") || days.includes("every_day")))) {
        return { field: prefix + "-days", reason: "Choose a preset or one to seven different days." };
      }
      if (times.length > 8 || new Set(times).size !== times.length ||
          times.some(time => !/^(?:[01]\d|2[0-3]):[0-5]\d$/.test(time))) {
        return { field: prefix + "-times", reason: "Enter one to eight different times in HH:MM format." };
      }
      conditions.push({ kind: "timer", calendar: { days: [...days], times } });
    }
  }
  return conditions;
}
