import { describe, expect, it } from "vitest";
import type { SourceStepBriefingTarget, SourceWalkEffect } from "../../api/types.ts";
import type { WalkStep } from "./walk-model.ts";
import { WalkBriefingTargets } from "./walk-briefing-targets.ts";

const target = (key: string, fingerprint: string): SourceStepBriefingTarget => ({
  kind: "command", target_key: key, scope_fingerprint: fingerprint, scope: { kind: "command", root_ids: ["r"] },
});

const outsideTarget = (key: string, fingerprint: string, effectIds: string[]): SourceStepBriefingTarget => ({
  kind: "outside",
  target_key: key,
  scope_fingerprint: fingerprint,
  effect_ids: effectIds,
  scope: { kind: "outside", root_ids: ["r"] },
});

describe("WalkBriefingTargets", () => {
  it("keeps targets every page agrees on", () => {
    const targets = new WalkBriefingTargets();
    targets.add({ "command:a": target("command:a", "f1") });
    targets.add({ "command:a": target("command:a", "f1"), "e1": target("e1", "f2") });
    expect([...targets.resolved().keys()].sort()).toEqual(["command:a", "e1"]);
  });

  it("drops a group two pages list differently instead of joining them", () => {
    const targets = new WalkBriefingTargets();
    targets.add({ "command:a": target("command:a", "first-page") });
    targets.add({ "command:a": target("command:a", "second-page") });
    targets.add({ "command:a": target("command:a", "first-page") });
    expect(targets.resolved().has("command:a")).toBe(false);
  });

  it("suppresses partial outside targets and orphaned tail keys after merge while retaining complete groups", () => {
    const targets = new WalkBriefingTargets();
    targets.add({
      "outside:same-1": outsideTarget("outside:same-1", "fp-same", ["same-1", "same-2"]),
      "outside:split-1": outsideTarget("outside:split-1", "fp-split-p1", ["split-1", "split-2"]),
      "command:cmd-1": target("command:cmd-1", "fp-cmd"),
    });
    targets.add({
      "outside:split-3": outsideTarget("outside:split-3", "fp-split-p2", ["split-3", "split-4"]),
    });

    const steps = [
      {
        kind: "outside",
        key: "outside:same-1",
        ordinal: 1,
        effects: [{ id: "same-1" }, { id: "same-2" }] as SourceWalkEffect[],
        toolCallId: null,
        label: "outside",
      },
      {
        kind: "outside",
        key: "outside:split-1",
        ordinal: 4,
        effects: [{ id: "split-1" }, { id: "split-2" }, { id: "split-3" }, { id: "split-4" }] as SourceWalkEffect[],
        toolCallId: null,
        label: "outside",
      },
      {
        kind: "command",
        key: "command:cmd-1",
        ordinal: 3,
      },
    ] as unknown as WalkStep[];

    const reconciled = targets.reconcile(steps);
    expect(reconciled.get("outside:same-1")?.effect_ids).toEqual(["same-1", "same-2"]);
    expect(reconciled.get("command:cmd-1")?.scope_fingerprint).toBe("fp-cmd");
    expect(reconciled.has("outside:split-1")).toBe(false);
    expect(reconciled.has("outside:split-3")).toBe(false);
  });
});
