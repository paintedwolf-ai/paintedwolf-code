import type { WatchCondition, WatchGate } from "../api/types.ts";

export function selectorKey(value?: WatchGate | WatchCondition | null) {
  return [value?.kind, value?.root_id, value?.path, value?.glob, value?.ref].join("\0");
}

export function scheduleKey(conditions: readonly WatchCondition[]) {
  return JSON.stringify(conditions.map(c => JSON.stringify([
    selectorKey(c), c.every_minutes, c.at, c.delay_ms,
    c.calendar?.days.slice().sort(), c.calendar?.times.slice().sort(),
  ])).sort());
}
