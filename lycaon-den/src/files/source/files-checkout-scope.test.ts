import { createEffect, createRoot, createSignal } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import type { AppStore } from "../../store/app-state-model.ts";
import {
  activeProjectWorktreeIds,
  resetWorkspaceRootCheckoutsForTests,
  selectedProjectWorktreeIds,
} from "./files-checkout-scope.ts";

function makeStore(targets: Record<string, string>, epoch = 0): AppStore {
  return {
    state: {
      gitWorktreeEpoch: epoch,
      gitWorktreeTargets: targets,
    },
  } as unknown as AppStore;
}

describe("files-checkout-scope", () => {
  afterEach(() => {
    resetWorkspaceRootCheckoutsForTests();
  });

  it("defers checkoutScopeEpoch writes inside createEffect without throwing and coalesces multi-project updates", async () => {
    const [store, setStore] = createSignal(
      makeStore({ "proj-a\0repo-1": "wt-a1", "proj-b\0repo-2": "wt-b1" }, 1),
    );
    const observedA: Array<readonly string[] | undefined> = [];
    const observedB: Array<readonly string[] | undefined> = [];

    const dispose = createRoot((d) => {
      createEffect(
        () => ({
          a: selectedProjectWorktreeIds(store(), "proj-a"),
          b: selectedProjectWorktreeIds(store(), "proj-b"),
        }),
        () => {},
      );
      createEffect(
        () => activeProjectWorktreeIds("proj-a"),
        (ids) => {
          observedA.push(ids ? [...ids] : undefined);
        },
      );
      createEffect(
        () => activeProjectWorktreeIds("proj-b"),
        (ids) => {
          observedB.push(ids ? [...ids] : undefined);
        },
      );
      return d;
    });

    const drainMicrotasks = async () => {
      for (let i = 0; i < 4; i += 1) {
        await Promise.resolve();
      }
    };

    try {
      await drainMicrotasks();
      expect(activeProjectWorktreeIds("proj-a")).toEqual(["wt-a1"]);
      expect(activeProjectWorktreeIds("proj-b")).toEqual(["wt-b1"]);
      expect(observedA.at(-1)).toEqual(["wt-a1"]);
      expect(observedB.at(-1)).toEqual(["wt-b1"]);

      // Unbind/delete proj-a's worktree while keeping proj-b intact.
      setStore(makeStore({ "proj-b\0repo-2": "wt-b1" }, 2));
      await drainMicrotasks();

      expect(activeProjectWorktreeIds("proj-a")).toBeUndefined();
      expect(activeProjectWorktreeIds("proj-b")).toEqual(["wt-b1"]);
      expect(observedA.at(-1)).toBeUndefined();
      expect(observedB.at(-1)).toEqual(["wt-b1"]);
    } finally {
      dispose();
    }
  });
});
