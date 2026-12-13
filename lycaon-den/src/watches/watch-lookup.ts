import type { LycaonClient } from "../api/client.ts";
import { LycaonApiError } from "../api/http.ts";
import type { StandingWatch } from "../api/types.ts";

/** The active list deliberately omits completed watches. Confirm the full identity on fallback. */
export async function lookupStandingWatch(client: LycaonClient, projectId: string, id: string): Promise<StandingWatch | undefined> {
  try {
    const item = await client.getProjectWatch(projectId, id);
    const watch = item.standing_watch;
    if (item.owner_kind === "person" && item.project_id === projectId && item.watch_id === id &&
        watch?.project_id === projectId && watch.watch_id === id && watch.revision > 0) return watch;
  } catch (error) {
    if (!(error instanceof LycaonApiError && error.status === 404)) throw error;
  }
}
