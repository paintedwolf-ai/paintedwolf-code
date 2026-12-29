import { WATCH_CONDITION_KIND, WATCH_RUN_STATUS } from "../api/vocab.generated.ts";
import { LycaonApiError } from "../api/http.ts";
import { watchTimerSchedule } from "./watch-timer-schedule.ts";
import type {
  StandingWatch,
  WatchCalendarSchedule,
  WatchCondition,
  WatchRun,
} from "../api/types.ts";

export const DEFAULT_RUN_SPEND_LIMIT_NANO_USD = 2_000_000_000;
export const DEFAULT_DAILY_RUN_CAP = 8;
export const DEFAULT_MIN_GAP_MINUTES = 15;

export type Day = WatchCalendarSchedule["days"][number];
export type Weekday = Exclude<Day, "every_day" | "weekdays">;

/** Keyed by the generated day union, so a new wire day fails typecheck until it has a label. */
export const DAY_LABELS: Record<Day, string> = {
  every_day: "Every day",
  weekdays: "Weekdays",
  monday: "Monday",
  tuesday: "Tuesday",
  wednesday: "Wednesday",
  thursday: "Thursday",
  friday: "Friday",
  saturday: "Saturday",
  sunday: "Sunday",
};

/** Specific days in calendar order. */
export const WEEKDAYS: readonly Weekday[] = (Object.keys(DAY_LABELS) as Day[])
  .filter((day): day is Weekday => day !== "every_day" && day !== "weekdays");

export function viewerTimeZone(): string {
  try {
    const tz = Intl.DateTimeFormat().resolvedOptions().timeZone;
    if (tz && tz.trim()) return tz.trim();
  } catch {
    // Fall back to UTC when Intl lacks a host zone.
  }
  return "UTC";
}

export function isValidTimeZone(tz: string): boolean {
  const trimmed = tz.trim();
  if (!trimmed || /^[+-]/.test(trimmed)) return false;
  try {
    new Intl.DateTimeFormat("en-US", { timeZone: trimmed });
    return true;
  } catch {
    return false;
  }
}

/** Formats `every_minutes` in the largest exact unit per standing-watches spec. */
function formatEveryMinutes(minutes: number): string {
  if (minutes === 1) return "Every minute";
  if (minutes === 10_080) return "Every week";
  if (minutes > 0 && minutes % 1_440 === 0) {
    const days = minutes / 1_440;
    return days === 1 ? "Every day" : `Every ${days} days`;
  }
  if (minutes > 0 && minutes % 60 === 0) {
    const hours = minutes / 60;
    return hours === 1 ? "Every hour" : `Every ${hours} hours`;
  }
  return `Every ${minutes} minutes`;
}

function formatCalendarSchedule(
  cal: WatchCalendarSchedule,
  timeZone?: string,
): string {
  let daysLabel = "Selected days";
  if (cal.days.includes("every_day")) {
    daysLabel = DAY_LABELS.every_day;
  } else if (cal.days.includes("weekdays")) {
    daysLabel = DAY_LABELS.weekdays;
  } else if (cal.days.length > 0) {
    daysLabel = cal.days.map((d) => DAY_LABELS[d]).join(", ");
  }
  const timesLabel = cal.times.join(", ");
  const zoneSuffix = timeZone?.trim() ? ` (${timeZone.trim()})` : "";
  return `${daysLabel} at ${timesLabel}${zoneSuffix}`;
}

function formatWatchCondition(
  cond: WatchCondition,
  opts?: { timeZone?: string; repeat?: boolean },
): string {
  const tz = opts?.timeZone?.trim();
  switch (cond.kind) {
    case WATCH_CONDITION_KIND.TIMER: {
      const schedule = watchTimerSchedule(cond);
      switch (schedule.mode) {
        case "calendar":
          return formatCalendarSchedule(schedule.calendar, tz);
        case "every":
          return formatEveryMinutes(schedule.everyMinutes);
        case "at": {
          const suffix = tz ? ` (${tz})` : "";
          return `At ${schedule.at.replace("T", " ")}${suffix}`;
        }
        case "delay": {
          if (schedule.delayMs % 60_000 === 0) {
            const mins = schedule.delayMs / 60_000;
            return opts?.repeat
              ? formatEveryMinutes(mins)
              : mins === 1
                ? "In 1 minute"
                : `In ${mins} minutes`;
          }
          const secs = Math.round(schedule.delayMs / 1_000);
          return opts?.repeat ? `Every ${secs}s` : `In ${secs}s`;
        }
        case "unknown":
          return "Timer";
      }
    }
    case WATCH_CONDITION_KIND.GIT_REF:
      return `When \`${cond.ref ?? "HEAD"}\` changes`;
    case WATCH_CONDITION_KIND.FILE_CHANGE:
      return `When files in \`${cond.path || "."}\` change`;
    case WATCH_CONDITION_KIND.PROCESS_DONE:
      return cond.process_id
        ? `When command ${cond.process_id} finishes`
        : "When command finishes";
    case WATCH_CONDITION_KIND.PROCESS_OUTPUT:
      return cond.process_id
        ? `When command ${cond.process_id} writes output`
        : "When command writes output";
    case WATCH_CONDITION_KIND.HTTP_READY:
      return `When ${cond.url ?? "endpoint"} responds`;
    case WATCH_CONDITION_KIND.PORT_READY:
      return `When ${cond.host ?? "127.0.0.1"}:${cond.port ?? 0} opens`;
    case WATCH_CONDITION_KIND.NEXT_WORKER_DONE:
      return "When next worker finishes";
    case WATCH_CONDITION_KIND.ALL_WORKERS_IDLE:
      return "When all workers are idle";
    case WATCH_CONDITION_KIND.WORKER_DECISION_NEEDED:
      return "When a worker needs a decision";
    case WATCH_CONDITION_KIND.WORKER_FAILED:
      return "When a worker fails";
    case WATCH_CONDITION_KIND.OVERLAY_PROMOTE_PENDING:
      return "When worker changes are ready";
    case WATCH_CONDITION_KIND.SCAN_DONE:
      return "When scan finishes";
  }
}

export function formatWatchConditionsSummary(
  conditions: readonly WatchCondition[],
  opts?: { timeZone?: string; repeat?: boolean },
): string {
  if (conditions.length === 0) return "No conditions";
  return conditions.map((c) => formatWatchCondition(c, opts)).join(" or ");
}

export function formatNanoUsdShort(nanoUsd: number): string {
  const usd = nanoUsd / 1_000_000_000;
  if (Number.isInteger(usd)) return `$${usd}`;
  const two = usd.toFixed(2);
  return `$${two.endsWith("0") ? two.slice(0, -1) : two}`;
}

export function formatActivitySpendHeader(
  standingWatches: readonly StandingWatch[],
  hasUnpricedFromHost?: boolean,
): string | null {
  const activeList = standingWatches.filter((w) => w.state !== "completed");
  if (activeList.length === 0) return null;
  const enabled = activeList.filter((w) => w.state === "enabled");
  if (
    hasUnpricedFromHost === true ||
    enabled.some((w) => w.allow_unpriced === true)
  ) {
    return "No daily spend limit";
  }
  const totalNano = enabled.reduce(
    (sum, w) => sum + w.daily_run_cap * w.run_spend_limit_nano_usd,
    0,
  );
  const count = activeList.length;
  const noun = count === 1 ? "standing watch" : "standing watches";
  return `Estimated limit ${formatNanoUsdShort(totalNano)} a day across ${count} ${noun}`;
}

export function formatStandingStateLabel(
  state: StandingWatch["state"],
  reason?: StandingWatch["state_reason"],
): string {
  switch (state) {
    case "enabled":
      return "Enabled";
    case "paused":
      if (reason === "consecutive_failures") return "Paused · 3 failed runs";
      if (reason === "source_unavailable") return "Paused · source unavailable";
      if (reason === "target_unavailable") return "Paused · target chat closed";
      return "Paused";
    case "disabled":
      return "Disabled · owner access removed";
    case "completed":
      return "Completed";
  }
}

export function formatWatchRunStatus(status: WatchRun["status"], reservedAt?: string): string {
  switch (status) {
    case WATCH_RUN_STATUS.PENDING:
      return "Pending";
    case WATCH_RUN_STATUS.QUEUED:
      return reservedAt ? "Starting" : "Queued";
    case WATCH_RUN_STATUS.RUNNING:
      return "Running";
    case WATCH_RUN_STATUS.WAITING_FOR_OWNER:
      return "Waiting on approval";
    case WATCH_RUN_STATUS.COMPLETED:
      return "Completed";
    case WATCH_RUN_STATUS.FAILED:
      return "Failed";
    case WATCH_RUN_STATUS.FENCED:
      return "Spend limit reached";
    case WATCH_RUN_STATUS.CANCELED:
      return "Canceled";
    case WATCH_RUN_STATUS.SKIPPED_OVERLAP:
      return "Skipped · prior run active";
    case WATCH_RUN_STATUS.SKIPPED_UNCHANGED:
      return "Skipped · gate unchanged";
    case WATCH_RUN_STATUS.SKIPPED_DAILY_CAP:
      return "Skipped · daily cap reached";
    case WATCH_RUN_STATUS.SKIPPED_BUSY:
      return "Skipped · target chat busy";
    case WATCH_RUN_STATUS.MISSED:
      return "Missed while closed";
  }
}

export function formatFirstPromptLine(
  prompt: string,
  maxChars = 96,
): { text: string; shortened: boolean } {
  const trimmed = prompt.trim();
  const lines = trimmed.split(/\r?\n/);
  const first = (lines[0] ?? "").trim();
  const hasMoreLines = lines.slice(1).some((line) => line.trim().length > 0);
  const chars = Array.from(first);
  if (chars.length > maxChars) {
    const limit = Math.max(1, maxChars - 1);
    return {
      text: `${chars.slice(0, limit).join("").trimEnd()}…`,
      shortened: true,
    };
  }
  if (hasMoreLines) {
    return {
      text: first ? `${first}…` : "…",
      shortened: true,
    };
  }
  return { text: first, shortened: false };
}

export function formatHostWatchError(err: unknown): string {
  if (err instanceof LycaonApiError) {
    const title = err.title?.trim();
    const msg = err.message.trim();
    if (title && msg && !msg.startsWith(title)) return `${title}: ${msg}`;
    return msg || title || "Watch action failed.";
  }
  return err instanceof Error ? err.message : String(err);
}
