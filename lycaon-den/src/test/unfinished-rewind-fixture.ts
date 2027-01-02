import { syncUnfinishedRewindsFromSnapshot } from "../chat/recovery/session-recovery.ts";
import { resetAppStateSnapshotForTests } from "../store/app-state-snapshot.ts";

/** Starts from an app with no stored state, as a first launch does. */
export function resetUnfinishedRewinds(): void {
  resetAppStateSnapshotForTests();
  syncUnfinishedRewindsFromSnapshot();
}
