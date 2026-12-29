import { APP_SCOPE } from "../notices/notice-scope.ts";
import {
  getLycaonClient,
  getRegisteredNoticeStore,
} from "../platform/connection/app-connection.ts";
import { initContributionStore } from "./contribution-store.ts";

/** Wires the contribution store to the app's lazy client and notice-store seams. */
export function bootstrapContributionStore(): void {
  initContributionStore(
    getLycaonClient,
    () => getRegisteredNoticeStore()?.reporterFor(APP_SCOPE) ?? null,
  );
}
