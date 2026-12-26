// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../api/client.ts";
import type { ContentReviewRule, ReviewSettingsResponse } from "../api/types.ts";
import { createSettingsStore } from "../store/settings-store.ts";
import { stubClient } from "../test/client-fixture.ts";
import { defineSettingsForm } from "./settings-form.ts";

const named = (rules: readonly ContentReviewRule[]) => rules.filter((rule) => rule.path !== "");
const rules = (...paths: string[]): ContentReviewRule[] => paths.map((path) => ({ path }));
const ORIGINAL = rules("original");

/** A host that applies a save when it arrives and answers only when told to. */
function settingsHost() {
  let held = ORIGINAL;
  let waiting: ((outcome: "answer" | "refuse" | "lose the answer") => void) | undefined;
  let mostAtOnce = 0;
  const review = (): ReviewSettingsResponse => ({ scope: "project", review_paths: held, merged_from: [] });
  const store = createSettingsStore();
  store.actions.setReview(review());
  const formOf = defineSettingsForm({
    read: (state) => state.review && { review_paths: state.review.review_paths },
    finished: ({ review_paths }) => ({ review_paths: named(review_paths) }),
    send: (_client: LycaonClient, fields) => new Promise<ReviewSettingsResponse>((resolve, reject) => {
      mostAtOnce = Math.max(mostAtOnce, waiting ? 2 : 1);
      waiting = (outcome) => {
        waiting = undefined;
        if (outcome !== "refuse") held = named(fields.review_paths ?? held);
        if (outcome === "answer") resolve(review());
        else reject(new Error(outcome));
      };
    }),
    receive: (actions, answer) => actions.setReview(answer),
  });
  return {
    store,
    form: formOf(store),
    held: () => held,
    mostAtOnce: () => mostAtOnce,
    async settle(outcome: "answer" | "refuse" | "lose the answer") {
      waiting?.(outcome);
      await vi.advanceTimersByTimeAsync(0);
    },
    refresh: () => store.actions.setReview(review()),
  };
}

const CHOICES = {
  "edit": rules("first"),
  "edit again": rules("second"),
  "put back": ORIGINAL,
  "add an unfinished row": [...rules("first"), { path: "" }],
} as const;
type Choice = keyof typeof CHOICES;
const OTHER_STEPS = ["wait", "answer", "refuse", "lose the answer", "refresh"] as const;
type Step = Choice | (typeof OTHER_STEPS)[number];
const STEPS: Step[] = [...(Object.keys(CHOICES) as Choice[]), ...OTHER_STEPS];

function sequences(length: number): Step[][] {
  if (length === 0) return [[]];
  return sequences(length - 1).flatMap((start) => STEPS.map((step) => [...start, step]));
}

describe("settings that save themselves", () => {
  beforeEach(() => { vi.useFakeTimers(); });
  afterEach(() => { vi.useRealTimers(); });

  it.each(STEPS)("save and show what was chosen last, whatever happens before and after: %s", async (second) => {
    const client = stubClient({});
    for (const rest of sequences(3)) {
      const host = settingsHost();
      let chosen: ContentReviewRule[] = ORIGINAL;
      const order: Step[] = ["edit", second, ...rest];
      for (const step of order) {
        if (step in CHOICES) {
          chosen = [...CHOICES[step as Choice]];
          host.form.edit(client, { review_paths: chosen });
        } else if (step === "wait") await vi.advanceTimersByTimeAsync(400);
        else if (step === "refresh") host.refresh();
        else await host.settle(step as "answer");
        expect(host.form.value()?.review_paths, order.join(", ")).toEqual(chosen);
      }
      // The page is opened again and the host answers everything.
      host.form.resume(client);
      for (let i = 0; i < 3; i++) {
        await vi.advanceTimersByTimeAsync(400);
        await host.settle("answer");
      }
      expect(host.held(), order.join(", ")).toEqual(named(chosen));
      expect(host.form.value()?.review_paths, order.join(", ")).toEqual(chosen);
      expect(host.form.dirty(), order.join(", ")).toBe(false);
      expect(host.mostAtOnce(), order.join(", ")).toBeLessThanOrEqual(1);
      expect(vi.getTimerCount(), order.join(", ")).toBe(0);
    }
  });

  it("follows the host again once nothing is being edited", async () => {
    const host = settingsHost();
    const client = stubClient({});
    host.form.edit(client, { review_paths: rules("first") });
    await vi.advanceTimersByTimeAsync(400);
    await host.settle("answer");
    host.store.actions.setReview({ scope: "project", review_paths: rules("from elsewhere"), merged_from: [] });
    expect(host.form.value()?.review_paths).toEqual(rules("from elsewhere"));
  });

  it("sends a pending edit when the window closes", async () => {
    const host = settingsHost();
    host.form.edit(stubClient({}), { review_paths: rules("first") });
    window.dispatchEvent(new Event("pagehide"));
    await host.settle("answer");
    expect(host.held()).toEqual(rules("first"));
  });

  it("takes a submitted choice back when the host refuses it", async () => {
    const host = settingsHost();
    const submitted = host.form.submit(stubClient({}), { review_paths: rules("refused") });
    const refused = expect(submitted).rejects.toThrow("refuse");
    await host.settle("refuse");
    await refused;
    expect(host.form.value()?.review_paths).toEqual(ORIGINAL);
    expect(host.held()).toEqual(ORIGINAL);
  });
});
