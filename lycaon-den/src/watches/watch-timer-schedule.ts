import type { WatchCalendarSchedule, WatchCondition } from "../api/types.ts";

/** A timer's schedule is the one schedule field it sets; the host refuses a timer that sets none or several. */
export type WatchTimerSchedule =
  | { mode: "delay"; delayMs: number }
  | { mode: "every"; everyMinutes: number }
  | { mode: "at"; at: string }
  | { mode: "calendar"; calendar: WatchCalendarSchedule }
  | { mode: "unknown" };

/** Schedule of a timer condition; `unknown` when it does not set exactly one schedule field. */
export function watchTimerSchedule(cond: WatchCondition): WatchTimerSchedule {
  const set: WatchTimerSchedule[] = [];
  if (cond.delay_ms != null && cond.delay_ms > 0) set.push({ mode: "delay", delayMs: cond.delay_ms });
  if (cond.every_minutes != null && cond.every_minutes > 0) set.push({ mode: "every", everyMinutes: cond.every_minutes });
  const at = cond.at?.trim();
  if (at) set.push({ mode: "at", at });
  if (cond.calendar) set.push({ mode: "calendar", calendar: cond.calendar });
  return set.length === 1 && set[0] ? set[0] : { mode: "unknown" };
}
