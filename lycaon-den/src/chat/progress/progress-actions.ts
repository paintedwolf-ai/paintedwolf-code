import type { LycaonClient } from "../../api/client.ts";
import type { ProgressDigest } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";

type OwedProgress = {
  epoch: number;
  revision: number;
};

const owedByStore = new WeakMap<AppStore, OwedProgress>();

function currentOwed(appStore: AppStore): OwedProgress | undefined {
  const entry = owedByStore.get(appStore);
  if (!entry) return undefined;
  if (entry.epoch !== appStore.state.sessionViewEpoch) {
    owedByStore.delete(appStore);
    return undefined;
  }
  return entry;
}

/** Records a newer progress revision observed for the current view epoch. */
export function noteProgressRevision(appStore: AppStore, revision: number): void {
  const epoch = appStore.state.sessionViewEpoch;
  const applied = appStore.state.progress?.revision ?? 0;
  if (revision <= applied) return;
  const existing = currentOwed(appStore);
  if (existing && existing.revision >= revision) return;
  owedByStore.set(appStore, { epoch, revision });
}

/** Reports whether the current view owes a progress revision above what is applied. */
export function progressOwed(appStore: AppStore): boolean {
  const entry = currentOwed(appStore);
  if (!entry) return false;
  const applied = appStore.state.progress?.revision ?? 0;
  if (applied >= entry.revision) {
    owedByStore.delete(appStore);
    return false;
  }
  return true;
}

export async function refreshProgress(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  minRevision = 0,
): Promise<ProgressDigest | undefined> {
  if (!sessionId.trim()) return undefined;
  const epoch = appStore.state.sessionViewEpoch;
  const digest = await client.getSessionProgress(sessionId);
  if (minRevision > 0 && digest.revision < minRevision) {
    return undefined;
  }
  appStore.actions.setProgress(sessionId, epoch, digest);
  const owed = currentOwed(appStore);
  if (
    owed &&
    owed.epoch === epoch &&
    appStore.state.currentSession?.id.trim() === sessionId.trim() &&
    digest.revision >= owed.revision
  ) {
    owedByStore.delete(appStore);
  }
  return digest;
}
