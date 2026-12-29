import { describe, expect, it } from "vitest";
import { SCHEMA_BOUNDS } from "../api/schema-bounds.generated.ts";
import { draftFromSeed, editPatch, normalizeDraft, type WatchDraft } from "./watch-draft.ts";
import { boundFolder, prepareSelector } from "./watch-selectors.ts";
import { resolveWatchInstant } from "./watch-instant.ts";
import { previewNextRuns, type StandingWatchEditorSeed } from "./watch-schedule-preview.ts";

const zone = "America/Los_Angeles";
const now = Date.parse("2026-12-13T21:06:45Z");
const folders = [
  { id: "a", label: "app", path: "/app" },
  { id: "b", label: "ui", path: "/ui" },
];
const seed: StandingWatchEditorSeed = {
  mode: "edit", watchId: "id", revision: 18,
  name: "Report", prompt: "Check\nstatus",
  conditions: [{ kind: "timer", every_minutes: 60 }],
  gate: { kind: "file_change", root_id: "@ui", path: ".", glob: "*.ts" },
  timeZone: zone, targetKind: "new_chat", targetSessionId: "", workflowId: "default",
  modelId: "override", dailyRunCap: 8, minGapMinutes: 15,
  runSpendLimitNanoUsd: 2_000_000_000, allowUnpriced: true, changedFields: new Set(),
};
const bounds = SCHEMA_BOUNDS.CreateStandingWatchRequest;
const interval = SCHEMA_BOUNDS.WatchCondition.every_minutes;
const usd = (nanoUsd: number) => (nanoUsd / 1e9).toFixed(2);
const normalize = (changes: Partial<WatchDraft> = {}) =>
  normalizeDraft({ ...draftFromSeed(seed), ...changes }, folders, ["default"], true, now);
const patch = (changes: Partial<WatchDraft>) => {
  const value = normalize(changes);
  if ("field" in value) throw new Error(value.reason);
  return editPatch(seed, value, 18, false);
};

describe("watch writes", () => {
  it("omits unchanged selectors, preserves exact clears and sends all alternatives on a zone change", () => {
    expect(patch({ prompt: "  update\nprocess  " })).toEqual({ revision: 18, prompt: "update\nprocess" });
    expect(patch({ modelId: "", gate: null, allowUnpriced: false })).toEqual({
      revision: 18, model_id: "", clear_gate: true, allow_unpriced: false,
    });
    expect(patch({ timeZone: "Europe/Paris" })).toEqual({
      revision: 18, time_zone: "Europe/Paris", conditions: seed.conditions,
    });
    expect(patch({ targetKind: "existing_chat", targetSessionId: "chat" })).toEqual({
      revision: 18, target: { kind: "existing_chat", session_id: "chat" },
    });
    expect(normalize({ targetKind: "existing_chat" })).toMatchObject({ field: "session" });
    expect(normalize({ workflowId: "retired" })).toMatchObject({ field: "workflow" });
  });

  it("keeps alternative schedules and preserves offset instants through zone changes", () => {
    const at = "2027-11-07T01:30:00-08:00";
    const conditions = [
      { id: 2, kind: "timer" as const, calendar: { days: ["tuesday" as const, "friday" as const], times: "08:30, 18:00" } },
      { id: 9, kind: "timer" as const, at },
    ];
    const update = patch({ conditions, timeZone: "America/New_York" });
    expect(update.conditions).toEqual([
      { kind: "timer", calendar: { days: ["tuesday", "friday"], times: ["08:30", "18:00"] } },
      { kind: "timer", at },
    ]);
    const reopened = draftFromSeed({ ...seed, conditions: update.conditions!, timeZone: update.time_zone! });
    expect(reopened.conditions[0]?.calendar).toEqual(conditions[0]?.calendar);
    expect(reopened.conditions[1]?.at).toBe(at);
    const repeated = normalizeDraft(reopened, folders, ["default"], true, now);
    expect(repeated).toMatchObject({ conditions: update.conditions, time_zone: update.time_zone });
  });

  it("counts trimmed code points, validates whole numbers and computes integer cents", () => {
    const name = "😀".repeat(bounds.name.maxLength);
    const prompt = "😀".repeat(bounds.prompt.maxLength);
    const spend = bounds.run_spend_limit_nano_usd;
    const { min_gap_minutes: gap, daily_run_cap: cap } = bounds;
    expect(normalize({ name: " " + name, prompt: prompt + " ", spendUsd: usd(spend.minimum), dailyRunCap: "3" }))
      .toMatchObject({ name, prompt, run_spend_limit_nano_usd: spend.minimum, daily_run_cap: 3 });
    expect(normalize({ name: name + "😀" })).toMatchObject({ field: "name" });
    expect(normalize({ prompt: prompt + "😀" })).toMatchObject({ field: "prompt" });
    const cent = 10_000_000;
    for (const spendUsd of ["", ".", "1.", usd(spend.minimum - cent), "1.001", usd(spend.maximum + cent), "1e2"]) {
      expect(normalize({ spendUsd })).toMatchObject({ field: "spend" });
    }
    for (const dailyRunCap of ["", String(cap.minimum - 1), "1.5", String(cap.maximum + 1)]) {
      expect(normalize({ dailyRunCap })).toMatchObject({ field: "cap" });
    }
    for (const minGapMinutes of ["", String(gap.minimum - 1), String(gap.maximum + 1)]) {
      expect(normalize({ minGapMinutes })).toMatchObject({ field: "gap" });
    }
    expect(normalize({
      dailyRunCap: String(cap.maximum), spendUsd: usd(spend.maximum), minGapMinutes: String(gap.maximum),
    })).toMatchObject({
      run_spend_limit_nano_usd: spend.maximum, min_gap_minutes: gap.maximum, daily_run_cap: cap.maximum,
    });
    expect(normalize({ dailyRunCap: String(cap.minimum) })).toMatchObject({ daily_run_cap: cap.minimum });
  });

  it("resolves unique labels without guessing detached folders or accepting escape paths", () => {
    const file = { kind: "file_change" as const, path: "src", root_id: " @ui " };
    const select = (glob: string) => prepareSelector({ ...file, glob }, folders, "gate");
    expect(boundFolder(folders, file.root_id)?.id).toBe("b");
    expect(boundFolder(folders.slice(0, 1), "b")).toBeUndefined();
    for (const label of ["b", "ui"]) {
      expect(boundFolder([...folders, { id: "c", path: "/c", label }], label)).toBeUndefined();
    }
    const limit = "é".repeat(128);
    expect(select(limit)).toMatchObject({ root_id: "@ui", glob: limit });
    for (const glob of [limit + "x", limit + "é"]) expect(select(glob)).toMatchObject({ field: "gate-glob" });
    for (const path of ["../src", "a/../../b", "/src", "C:/src", "..\\src"]) {
      expect(normalize({ gate: { ...file, path } })).toMatchObject({ field: "gate-path" });
    }
    expect(normalize({ conditions: [{ ...file, id: 1 }] })).toMatchObject({ field: "gate" });
    expect(normalize({ gate: { kind: "git_ref", root_id: "a", ref: "refs/" } })).toMatchObject({ field: "gate-ref" });
  });

  it("requires a single timer mode with distinct days and times", () => {
    const timer = { id: 8, kind: "timer" as const };
    for (const every_minutes of ["", String(interval.minimum - 1), String(interval.maximum + 1), "15.5"]) {
      expect(normalize({ conditions: [{ ...timer, every_minutes }] })).toMatchObject({ field: "condition-8-minutes" });
    }
    for (const minutes of [interval.minimum, interval.maximum]) {
      expect(normalize({ conditions: [{ ...timer, every_minutes: String(minutes) }] }))
        .toMatchObject({ conditions: [{ every_minutes: minutes }] });
    }
    for (const entry of [timer, { ...timer, at: "", every_minutes: "30" }]) {
      expect(normalize({ conditions: [entry] })).toMatchObject({ field: "condition-8-mode" });
    }
    for (const days of [["monday", "monday"], ["weekdays", "monday"]] as const) {
      expect(normalize({ conditions: [{ ...timer, calendar: { days: [...days], times: "01:00" } }] }))
        .toMatchObject({ field: "condition-8-days" });
    }
    expect(normalize({ conditions: [{ ...timer, calendar: { days: ["monday"], times: "01:00, 01:00" } }] }))
      .toMatchObject({ field: "condition-8-times" });
    const instant = (at: string) => normalize({ conditions: [{ ...timer, at }] });
    expect(instant("2026-12-13T13:06")).toMatchObject({ field: "condition-8-at" });
    expect(instant("2026-12-13T13:07")).toMatchObject({ conditions: [{ at: "2026-12-13T13:07" }] });
    expect(instant("2027-02-29T10:00")).toMatchObject({ field: "condition-8-at" });
    expect(normalize({ timeZone: "" })).toMatchObject({ field: "zone" });
  });
});

describe("estimated runs", () => {
  it("distinguishes daylight transitions and absolute instants", () => {
    expect(resolveWatchInstant("2027-03-14T02:30", zone)).toBe(Date.parse("2027-03-14T10:00Z"));
    expect(resolveWatchInstant("2027-11-07T01:30", zone)).toBe(Date.parse("2027-11-07T08:30Z"));
    expect(resolveWatchInstant("2027-11-07T01:30:00-08:00", zone)).toBe(Date.parse("2027-11-07T09:30Z"));
    expect(resolveWatchInstant("2027-02-29T01:30:00+03:00", zone)).toBeUndefined();
  });

  it("bounds, orders and deduplicates mixed schedules without inventing event dates", () => {
    const at = { kind: "timer" as const, at: "2026-12-13T14:06:45-08:00" };
    const event = { kind: "file_change" as const, root_id: "b", path: "src" };
    expect(previewNextRuns([event, at], zone, now, now)).toEqual([now + 3600000]);
    expect(previewNextRuns([event, ...seed.conditions, at], zone, now, now))
      .toEqual([1, 2, 3].map(n => now + n * 3600000));
    expect(previewNextRuns(seed.conditions, "", now, now)).toEqual([]);
    expect(previewNextRuns(seed.conditions, zone, now, now + 3600000, 1)).toEqual([now + 7200000]);
  });

  it("allows metadata-only edit on live mixed timer with unchanged elapsed At while rejecting modified past times, zone changes, and all-expired schedules", () => {
    const atNow = Date.parse("2026-11-24T14:10:00Z");
    const mixedSeed: StandingWatchEditorSeed = {
      ...seed,
      mode: "edit",
      watchId: "w-mixed",
      revision: 2,
      timeZone: "UTC",
      conditions: [
        { kind: "timer", at: "2026-11-24T14:05:00Z" },
        { kind: "timer", every_minutes: 30 },
      ],
    };
    const renamed = { ...draftFromSeed(mixedSeed), name: "Mixed timer renamed" };
    const normalized = normalizeDraft(renamed, folders, ["default"], true, atNow, mixedSeed);
    expect("field" in normalized).toBe(false);
    if (!("field" in normalized)) {
      const patch = editPatch(mixedSeed, normalized, 2, false);
      expect(patch).toEqual({ revision: 2, name: "Mixed timer renamed" });
    }

    // Modified past At is still rejected.
    const modifiedPast = {
      ...renamed,
      conditions: [
        { ...renamed.conditions[0]!, at: "2026-11-24T14:01:00Z" },
        renamed.conditions[1]!,
      ],
    };
    expect(normalizeDraft(modifiedPast, folders, ["default"], true, atNow, mixedSeed))
      .toMatchObject({ field: "condition-0-at" });

    // Time zone change with elapsed At is still rejected.
    expect(normalizeDraft({ ...renamed, timeZone: "America/New_York" }, folders, ["default"], true, atNow, mixedSeed))
      .toMatchObject({ field: "condition-0-at" });

    // All-expired multi-At schedule is still rejected.
    const expiredSeed: StandingWatchEditorSeed = {
      ...mixedSeed,
      conditions: [
        { kind: "timer", at: "2026-11-24T14:05:00Z" },
        { kind: "timer", at: "2026-11-24T14:08:00Z" },
      ],
    };
    expect(normalizeDraft({ ...draftFromSeed(expiredSeed), name: "Expired rename" }, folders, ["default"], true, atNow, expiredSeed))
      .toMatchObject({ field: "condition-0-at" });

    // Keep mode still refuses elapsed At.
    const keepSeed: StandingWatchEditorSeed = { ...mixedSeed, mode: "keep" };
    expect(normalizeDraft(draftFromSeed(keepSeed), folders, ["default"], true, atNow, keepSeed))
      .toMatchObject({ field: "condition-0-at" });
  });

  it("preserves an unchanged sub-cent spend limit on metadata edits and omits space-only renames", () => {
    const subCentSeed: StandingWatchEditorSeed = {
      ...seed,
      runSpendLimitNanoUsd: 105_000_000, // $0.105
    };
    const unchangedNameDraft = { ...draftFromSeed(subCentSeed), name: "  Report  " };
    const unchangedNorm = normalizeDraft(unchangedNameDraft, folders, ["default"], true, now, subCentSeed);
    expect("field" in unchangedNorm).toBe(false);
    if (!("field" in unchangedNorm)) {
      expect(unchangedNorm.run_spend_limit_nano_usd).toBe(105_000_000);
      expect(editPatch(subCentSeed, unchangedNorm, 18, false)).toEqual({ revision: 18 });
    }

    const renamedDraft = { ...draftFromSeed(subCentSeed), name: "  Renamed Report  " };
    const renamedNorm = normalizeDraft(renamedDraft, folders, ["default"], true, now, subCentSeed);
    expect("field" in renamedNorm).toBe(false);
    if (!("field" in renamedNorm)) {
      expect(renamedNorm.run_spend_limit_nano_usd).toBe(105_000_000);
      expect(editPatch(subCentSeed, renamedNorm, 18, false)).toEqual({
        revision: 18,
        name: "Renamed Report",
      });
    }

    // Changing the sub-cent spend field to another invalid sub-cent value is still rejected.
    expect(normalizeDraft({ ...draftFromSeed(subCentSeed), spendUsd: "0.205" }, folders, ["default"], true, now, subCentSeed))
      .toMatchObject({ field: "spend" });

    // Changing it to a valid cent amount updates run_spend_limit_nano_usd.
    const editedSpendNorm = normalizeDraft({ ...draftFromSeed(subCentSeed), spendUsd: "0.25" }, folders, ["default"], true, now, subCentSeed);
    expect("field" in editedSpendNorm).toBe(false);
    if (!("field" in editedSpendNorm)) {
      expect(editPatch(subCentSeed, editedSpendNorm, 18, false)).toEqual({
        revision: 18,
        run_spend_limit_nano_usd: 250_000_000,
      });
    }
  });
});
