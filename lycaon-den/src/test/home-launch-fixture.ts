import { reconcile } from "solid-js/store";
import { launchStore } from "../home/launch/home-launch-state.ts";
import { memoryHomeOutbox } from "../home/launch/home-outbox-memory.ts";
import type { HomeOutbox } from "../home/launch/home-outbox.ts";

export function resetHomeLaunchesForTest(outbox: HomeOutbox = memoryHomeOutbox()): void {
  launchStore.outbox = () => outbox;
  launchStore.removedHere.clear();
  launchStore.pendingSubmissions.clear();
  launchStore.heldBytes.clear();
  launchStore.compositionToSave = undefined;
  launchStore.writeChain = Promise.resolve();
  launchStore.setState(reconcile({ loaded: false, records: {}, runtime: {} }));
}

export function flushHomeLaunchWrites(): Promise<void> {
  return launchStore.writeChain;
}
