import { createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { formatHostWatchError } from "../../watches/watch-format.ts";

/** This instance belongs to one project stage, including trips to the editor. */
export function createActivityActions(client: () => LycaonClient | null) {
  const [rows, setRows] = createSignal<ReadonlyMap<string, string | null>>(new Map());
  const update = (key: string, value?: string | null) => setRows(previous => {
    const next = new Map(previous);
    if (value === undefined) next.delete(key);
    else next.set(key, value);
    return next;
  });
  const busy = (key: string) => rows().get(key) === null;
  const run = async (key: string, action: (client: LycaonClient) => Promise<unknown>) => {
    const backend = client();
    if (!backend || busy(key)) return;
    update(key, null);
    try {
      await action(backend);
      update(key);
    } catch (error) {
      update(key, formatHostWatchError(error));
    }
  };
  return { busy, run, error: (key: string) => rows().get(key) };
}

export type ActivityActions = ReturnType<typeof createActivityActions>;
