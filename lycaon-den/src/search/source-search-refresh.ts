import { createEffect } from "solid-js";
import { subscribeSourceInvalidation } from "../files/source/source-invalidation.ts";
import { subscribeSourceIndexGenerations } from "../files/source/source-index-events.ts";
import { createBoundedDebouncedAsyncScheduler } from "../store/coalesced-async.ts";

type Options = {
  /** False when the caller revalidates its own return. */
  revalidateOnReturn?: boolean;
};

/** Search may span projects. Subscribe while active and revalidate on return. */
export function createSourceSearchRefresh(
  active: () => boolean,
  refresh: () => Promise<void>,
  { revalidateOnReturn = true }: Options = {},
): void {
  let initialized = false;
  createEffect(active, (live) => {
    const returning = initialized && revalidateOnReturn;
    initialized = true;
    if (!live) return;
    const scheduler = createBoundedDebouncedAsyncScheduler(async () => {
      if (active()) await refresh();
    }, 400, 2000);
    const unsubscribeSource = subscribeSourceInvalidation(scheduler.schedule);
    const unsubscribeIndex = subscribeSourceIndexGenerations(scheduler.schedule);
    if (returning) scheduler.schedule();
    return () => { unsubscribeSource(); unsubscribeIndex(); scheduler.cancel(); };
  }, { schedule: true });
}
