import {
  getLycaonClient,
  subscribeProjectEvents,
  waitForProjectEvents,
} from "../../platform/connection/app-connection.ts";
import type { AppStore } from "../../store/app-state-model.ts";

/** Wait for project events. Whoever opens the chat reads its board. */
export async function prepareProjectScope(
  appStore: AppStore,
  projectId: string,
): Promise<void> {
  if (!getLycaonClient()) return;
  subscribeProjectEvents(appStore, projectId);
  if (!(await waitForProjectEvents(projectId))) {
    throw new Error("Project event stream did not connect.");
  }
}
