import { createEffect, createSignal, onCleanup } from "solid-js";
import { widenWindowBy } from "../platform/windows/window-chrome.ts";

export type WindowClaim = {
  /** Asks the window for the width the pane needs. */
  claim: () => void;
  /** Refusals since the window last changed size. */
  refusals: () => number;
};

/** A width claim a fit-collapse control makes; a size change re-arms it. */
export function createWindowClaim(deps: {
  deficitPx: () => number;
  /** Read for its changes; any size change re-arms the claim. */
  rearmOn: () => unknown;
}): WindowClaim {
  const [refusals, setRefusals] = createSignal(0);
  let generation = 0;

  createEffect(deps.rearmOn, () => {
    generation += 1;
    setRefusals(0);
  }, { defer: true });

  onCleanup(() => {
    generation += 1;
  });

  return {
    claim: () => {
      const epoch = generation;
      void widenWindowBy(deps.deficitPx()).then((outcome) => {
        if (outcome === "no-room" && epoch === generation) {
          setRefusals((count) => count + 1);
        }
      });
    },
    refusals,
  };
}
