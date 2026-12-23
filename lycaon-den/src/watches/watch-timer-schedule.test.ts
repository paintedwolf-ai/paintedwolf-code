import { describe, expect, it } from "vitest";
import type { WatchCondition } from "../api/types.ts";
import { watchTimerSchedule, type WatchTimerSchedule } from "./watch-timer-schedule.ts";

const FIELDS = [
  ["delay", { delay_ms: 60_000 }],
  ["every", { every_minutes: 30 }],
  ["at", { at: "2027-01-01T09:00" }],
  ["calendar", { calendar: { days: ["weekdays"], times: ["09:00"] } }],
] as const satisfies readonly (readonly [WatchTimerSchedule["mode"], Partial<WatchCondition>])[];

describe("watchTimerSchedule", () => {
  it("names the one schedule field a timer sets and keeps any other shape unknown", () => {
    for (let mask = 0; mask < 1 << FIELDS.length; mask += 1) {
      const picked = FIELDS.filter((_, i) => mask & (1 << i));
      const cond: WatchCondition = Object.assign({ kind: "timer" as const }, ...picked.map(([, field]) => field));
      const expected = picked.length === 1 && picked[0] ? picked[0][0] : "unknown";
      expect(watchTimerSchedule(cond).mode).toBe(expected);
    }
  });
});
