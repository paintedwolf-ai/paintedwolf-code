import { isValidTimeZone } from "./watch-format.ts";

type LocalParts = {
  year: number;
  month: number;
  day: number;
  hour: number;
  minute: number;
  weekday: string;
};

let last: { zone: string; formatter: Intl.DateTimeFormat } | undefined;

export function getLocalParts(ms: number, timeZone: string): LocalParts {
  const fmt = last?.zone === timeZone ? last.formatter : new Intl.DateTimeFormat("en-US", {
    timeZone,
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    weekday: "long",
    hourCycle: "h23",
  });
  last = { zone: timeZone, formatter: fmt };
  let year = 1970;
  let month = 1;
  let day = 1;
  let hour = 0;
  let minute = 0;
  let weekday = "thursday";
  for (const p of fmt.formatToParts(new Date(ms))) {
    if (p.type === "year") year = Number(p.value);
    else if (p.type === "month") month = Number(p.value);
    else if (p.type === "day") day = Number(p.value);
    else if (p.type === "hour") hour = Number(p.value) % 24;
    else if (p.type === "minute") minute = Number(p.value);
    else if (p.type === "weekday") weekday = p.value.toLowerCase();
  }
  return { year, month, day, hour, minute, weekday };
}

function localOffsetMs(ms: number, timeZone: string): number {
  const p = getLocalParts(ms, timeZone);
  const asUtc = Date.UTC(p.year, p.month - 1, p.day, p.hour, p.minute, 0, 0);
  const rounded = Math.floor(ms / 60_000) * 60_000;
  return asUtc - rounded;
}

/** Resolves a local minute in `timeZone` across DST transitions. */
export function resolveLocalMinuteInZone(
  year: number,
  month: number,
  day: number,
  hour: number,
  minute: number,
  timeZone: string,
): number {
  const wallUtc = Date.UTC(year, month - 1, day, hour, minute, 0, 0);
  const earlyGuess = wallUtc - localOffsetMs(wallUtc - 24 * 3_600_000, timeZone);
  const earlyParts = getLocalParts(earlyGuess, timeZone);
  if (
    earlyParts.year === year &&
    earlyParts.month === month &&
    earlyParts.day === day &&
    earlyParts.hour === hour &&
    earlyParts.minute === minute
  ) {
    return earlyGuess;
  }
  const lateGuess = wallUtc - localOffsetMs(wallUtc + 24 * 3_600_000, timeZone);
  const lateParts = getLocalParts(lateGuess, timeZone);
  if (
    lateParts.year === year &&
    lateParts.month === month &&
    lateParts.day === day &&
    lateParts.hour === hour &&
    lateParts.minute === minute
  ) {
    return lateGuess;
  }
  // Nonexistent spring-forward local minute advances to the transition instant.
  let lo = Math.min(earlyGuess, lateGuess) - 3_600_000;
  let hi = Math.max(earlyGuess, lateGuess) + 3_600_000;
  while (hi - lo > 60_000) {
    const mid = Math.floor((lo + hi) / 120_000) * 60_000;
    const mp = getLocalParts(mid, timeZone);
    const midWall = Date.UTC(mp.year, mp.month - 1, mp.day, mp.hour, mp.minute);
    if (midWall < wallUtc) lo = mid;
    else hi = mid;
  }
  return hi;
}

export function formatLocalDateTimeInput(ms: number, timeZone: string): string {
  if (!isValidTimeZone(timeZone)) return "";
  const p = getLocalParts(ms, timeZone.trim());
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${p.year}-${pad(p.month)}-${pad(p.day)}T${pad(p.hour)}:${pad(p.minute)}`;
}

/** A local wall minute follows the selected zone. A stored offset pins the original instant. */
export function resolveWatchInstant(value: string, zone: string): number | undefined {
  if (!isValidTimeZone(zone)) return;
  const parts = /^(\d{4})-(\d{2})-(\d{2})T([01]\d|2[0-3]):([0-5]\d)(?::[0-5]\d(?:\.\d{1,9})?(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d))?$/.exec(value);
  if (!parts) return;
  const year = Number(parts[1]);
  const month = Number(parts[2]);
  const day = Number(parts[3]);
  const date = new Date(Date.UTC(year, month - 1, day));
  if (date.getUTCFullYear() !== year || date.getUTCMonth() + 1 !== month || date.getUTCDate() !== day) return;
  if (value.length === 16) {
    return resolveLocalMinuteInZone(year, month, day, Number(parts[4]), Number(parts[5]), zone.trim());
  }
  const ms = Date.parse(value);
  if (Number.isFinite(ms)) return ms;
}
