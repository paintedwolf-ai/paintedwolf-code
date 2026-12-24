import { refreshBoard } from "../actions/board-actions.ts";
import {
  getLycaonClient,
  projectEventsAreSubscribed,
  subscribeProjectEvents,
  waitForProjectEvents,
} from "../../platform/connection/app-connection.ts";
import type { AppStore } from "../../store/app-state-model.ts";

/** Wait for project events; fetch board and git on a new stream. */
export async function prepareProjectScope(
  appStore: AppStore,
  projectId: string,
): Promise<void> {
  const client = getLycaonClient();
  if (!client) return;
  const alreadyLive = projectEventsAreSubscribed(projectId);
  subscribeProjectEvents(appStore, projectId);
  if (!(await waitForProjectEvents(projectId))) {
    throw new Error("Project event stream did not connect.");
  }
  if (alreadyLive) return;
  void refreshBoard(appStore, client, projectId, undefined, {
    includeGit: true,
  }).catch(() => undefined);
}
