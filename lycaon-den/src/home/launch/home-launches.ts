import { deep, reconcile, snapshot } from "solid-js";
import type { HomeStart, SessionMode } from "../../api/types.ts";
import { APP_SCOPE } from "../../notices/notice-scope.ts";
import { publishNotice, withdrawNotice } from "../../notices/notice-store.ts";
import { afterPaint } from "../../ui/surface-reveal.ts";
import {
  FORGOTTEN_CAP,
  chipsNeedingAction,
  firstPromptAdmitted,
  withHostState,
  type CompositionRecord,
  type HomeOutboxManifest,
  type HostBinding,
  type LaunchChip,
  type LaunchRecord,
} from "./home-launch-model.ts";
import {
  launchStore,
  type CompositionContent,
  type CompositionSaveOutcome,
  type LaunchRuntime,
  type PendingCompositionClear,
  type PendingCompositionSave,
  type PendingCompositionWrite,
} from "./home-launch-state.ts";
import { markLaunch } from "./home-launch-diagnostics.ts";

const { state, setState, removedHere, pendingSubmissions, heldBytes } = launchStore;
const outbox = () => launchStore.outbox();

export const homeLaunches = {
  state,
  record(launchId: string): LaunchRecord | undefined {
    const record = state.records[launchId];
    if (record) deep(record);
    return snapshot(state.records)[launchId];
  },
  runtime(launchId: string): LaunchRuntime | undefined {
    const runtime = state.runtime[launchId];
    if (runtime) deep(runtime);
    return snapshot(state.runtime)[launchId];
  },
  /** Launches still waiting for a first turn, newest first. */
  pending: (): LaunchRecord[] =>
    Object.values(state.records)
      .filter((record) => record.intent !== "discard")
      .sort((a, b) => b.createdAt - a.createdAt),
};

function defaultRuntime(): LaunchRuntime {
  return { step: "starting", save: "pending" };
}

/** Loads saved launches and the last Home composition. */
export async function loadHomeLaunches(): Promise<{ composition?: CompositionRecord; foregroundLaunchId?: string }> {
  const manifest = await outbox().read();
  setState((draft) => {
    for (const record of manifest.launches) {
      draft.records[record.launchId] = record;
      draft.runtime[record.launchId] ??= { ...defaultRuntime(), save: "saved" };
    }
    draft.knownHost = manifest.knownHost;
    draft.foregroundLaunchId = manifest.foregroundLaunchId;
    draft.loaded = true;
  });
  return { composition: manifest.composition, foregroundLaunchId: manifest.foregroundLaunchId };
}

/** Picks up launches other windows saved or removed since the last write. */
export async function refreshHomeLaunches(): Promise<void> {
  adoptManifest(await outbox().read());
}

type HomeSubmission = {
  text: string;
  mode: SessionMode;
  chips: LaunchChip[];
  compositionId: string;
  compositionRevision: number;
};

/**
 * Creates the launch in memory and returns its id. Persistence and every host
 * call run after the chat paints; onCommitted names the launch to drive once
 * the composition's single launch is decided.
 */
export function submitHomeLaunch(submission: HomeSubmission, onCommitted: (launchId: string) => void): string {
  const launchId = crypto.randomUUID();
  markLaunch(launchId, "submit");
  const { knownHost } = snapshot(state);
  const record: LaunchRecord = {
    launchId,
    localRevision: 1,
    createdAt: Date.now(),
    compositionId: submission.compositionId,
    compositionRevision: submission.compositionRevision,
    text: submission.text,
    mode: submission.mode,
    chips: submission.chips,
    intent: "send",
    ...(knownHost ? { expectedHost: knownHost } : {}),
    promptOperationId: launchId,
  };
  let finishSubmission!: () => void;
  pendingSubmissions.set(launchId, new Promise<void>((resolve) => { finishSubmission = resolve; }));
  launchStore.submittedContent.set(launchId, {
    text: submission.text,
    mode: submission.mode,
    chips: submission.chips,
  });
  const settleSubmission = () => {
    pendingSubmissions.delete(launchId);
    launchStore.submittedContent.delete(launchId);
    finishSubmission();
  };
  setState((draft) => {
    draft.records[launchId] = record;
    draft.runtime[launchId] = defaultRuntime();
    draft.foregroundLaunchId = launchId;
  });
  afterPaint(() => {
    markLaunch(launchId, "first_render");
    // Without durable storage the launch still proceeds from memory.
    void persistSubmission(launchId, settleSubmission).then(
      (winner) => onCommitted(winner ?? launchId),
      () => onCommitted(launchId),
    );
  });
  return launchId;
}

/**
 * Commits the launch and consumes its composition revision in one manifest
 * write. Another window that already consumed the revision wins; its launch
 * id is returned so this window can show it instead.
 */
async function persistSubmission(launchId: string, settle: () => void): Promise<string | undefined> {
  if (!snapshot(state.records)[launchId]) { settle(); return undefined; }
  let winner = launchId;
  await writeManifest((manifest) => {
    const record = snapshot(state.records)[launchId];
    if (!record || manifest.forgotten?.includes(launchId)) return;
    const submitted = launchStore.submittedContent.get(launchId) ?? record;
    const consumed = manifest.launches.find((other) =>
      other.launchId !== launchId &&
      other.compositionId === record.compositionId &&
      other.compositionRevision === record.compositionRevision &&
      sameSentCompositionContent(other, submitted));
    winner = consumed?.launchId ?? launchId;
    if (!consumed) {
      manifest.launches = [...manifest.launches.filter((other) => other.launchId !== launchId), unwrap(record)];
      const takenKey = `${record.compositionId}:${record.compositionRevision}`;
      const takenBase = launchStore.takenCompositionBases.get(takenKey);
      clearCompositionMatching(
        manifest,
        record.compositionId,
        record.compositionRevision,
        (stored) =>
          sameSentCompositionContent(stored, submitted) ||
          (takenBase !== undefined && sameExactCompositionContent(stored, takenBase)),
      );
    }
    if (snapshot(state).foregroundLaunchId === launchId) manifest.foregroundLaunchId = winner;
  }, launchId, (committed) => {
    if (committed && winner !== launchId) {
      setState((draft) => {
        delete draft.records[launchId];
        delete draft.runtime[launchId];
        if (draft.foregroundLaunchId === launchId) draft.foregroundLaunchId = winner;
      });
    }
    const settledRecord = snapshot(state.records)[launchId];
    if (settledRecord) {
      launchStore.takenCompositionBases.delete(
        `${settledRecord.compositionId}:${settledRecord.compositionRevision}`,
      );
    }
    settle();
  });
  if (winner === launchId) markLaunch(launchId, "local_commit");
  return winner;
}

/** A record saved without a mode is an agent draft. */
function compositionMode(record: Pick<CompositionRecord, "mode">): SessionMode {
  return record.mode === undefined ? "agent" : record.mode;
}

function sameSentCompositionContent(
  a: Pick<CompositionRecord, "text" | "mode" | "chips">,
  b: Pick<CompositionRecord, "text" | "mode" | "chips">,
): boolean {
  return (
    a.text.trim() === b.text.trim() &&
    compositionMode(a) === compositionMode(b) &&
    JSON.stringify(a.chips) === JSON.stringify(b.chips)
  );
}

function sameExactCompositionContent(
  a: Pick<CompositionRecord, "text" | "mode" | "chips">,
  b: Pick<CompositionRecord, "text" | "mode" | "chips">,
): boolean {
  return (
    a.text === b.text &&
    compositionMode(a) === compositionMode(b) &&
    JSON.stringify(a.chips) === JSON.stringify(b.chips)
  );
}

function clearCompositionMatching(
  manifest: HomeOutboxManifest,
  id: string,
  maxRevision: number,
  matches: (stored: CompositionContent) => boolean,
): void {
  if (
    manifest.composition?.id === id &&
    manifest.composition.revision <= maxRevision &&
    matches(manifest.composition)
  ) {
    manifest.composition = undefined;
  }
}

function resolveEffectiveBase(pending: PendingCompositionSave): CompositionContent | null {
  if (pending.predecessor && pending.predecessor.outcome === undefined) {
    return resolveEffectiveBase(pending.predecessor);
  }
  return pending.base;
}

function resolveEffectiveExpected(pending: PendingCompositionClear): CompositionContent | null {
  if (pending.predecessor && pending.predecessor.outcome === undefined) {
    return resolveEffectiveBase(pending.predecessor);
  }
  return pending.expected;
}

function sameLaunchContent(a: LaunchRecord, b: LaunchRecord): boolean {
  return (
    a.text === b.text &&
    a.mode === b.mode &&
    a.intent === b.intent &&
    a.compositionId === b.compositionId &&
    a.compositionRevision === b.compositionRevision &&
    a.promptOperationId === b.promptOperationId &&
    a.sendAttempted === b.sendAttempted &&
    a.destinationAccepted === b.destinationAccepted &&
    a.proposedText === b.proposedText &&
    JSON.stringify(a.chips) === JSON.stringify(b.chips) &&
    JSON.stringify(a.expectedHost ?? null) === JSON.stringify(b.expectedHost ?? null) &&
    JSON.stringify(a.host ?? null) === JSON.stringify(b.host ?? null) &&
    JSON.stringify(a.firstPrompt ?? null) === JSON.stringify(b.firstPrompt ?? null) &&
    JSON.stringify(a.hostState ?? null) === JSON.stringify(b.hostState ?? null)
  );
}

function launchAdvanced(stored: LaunchRecord, expected: LaunchRecord | undefined): boolean {
  if (!expected) return false;
  if (stored.localRevision > expected.localRevision) return true;
  if (stored.localRevision < expected.localRevision) return false;
  if ((stored.hostState?.revision ?? 0) > (expected.hostState?.revision ?? 0)) return true;
  return !sameLaunchContent(stored, expected);
}

/**
 * Replaces an existing launch with a new submission in one atomic manifest
 * transaction so reused byte-backed chips stay reachable across sweeps.
 * Revalidates that oldLaunchId is still present, not forgotten, and not
 * superseded by a newer revision in the stored manifest on every CAS attempt.
 * On rejection or supersession, removes the uncommitted replacement from local
 * state so later unrelated writes cannot publish it, preserves the old durable
 * manifest, invokes onRejected with the launch that remains, and never invokes
 * onCommitted.
 */
export function replaceHomeLaunch(
  oldLaunchId: string,
  submission: HomeSubmission,
  onCommitted: (launchId: string) => void,
  onRejected?: (remainingLaunchId: string | undefined) => void,
): string {
  const launchId = crypto.randomUUID();
  markLaunch(launchId, "submit");
  const { knownHost } = snapshot(state);
  const oldSnapshot = snapshot(state.records)[oldLaunchId];
  const oldRuntime = snapshot(state.runtime)[oldLaunchId];
  const requireStoredSource = !pendingSubmissions.has(oldLaunchId);
  const record: LaunchRecord = {
    launchId,
    localRevision: 1,
    createdAt: Date.now(),
    compositionId: submission.compositionId,
    compositionRevision: submission.compositionRevision,
    text: submission.text,
    mode: submission.mode,
    chips: submission.chips,
    intent: "send",
    ...(knownHost ? { expectedHost: knownHost } : {}),
    promptOperationId: launchId,
  };
  let finishSubmission!: () => void;
  pendingSubmissions.set(launchId, new Promise<void>((resolve) => { finishSubmission = resolve; }));
  launchStore.submittedContent.set(launchId, {
    text: submission.text,
    mode: submission.mode,
    chips: submission.chips,
  });
  const settleSubmission = () => {
    pendingSubmissions.delete(launchId);
    launchStore.submittedContent.delete(launchId);
    finishSubmission();
  };
  setState((draft) => {
    delete draft.records[oldLaunchId];
    delete draft.runtime[oldLaunchId];
    draft.records[launchId] = record;
    draft.runtime[launchId] = defaultRuntime();
    draft.foregroundLaunchId = launchId;
  });
  afterPaint(() => {
    markLaunch(launchId, "first_render");
    void persistReplacement(
      oldLaunchId,
      launchId,
      requireStoredSource,
      oldSnapshot,
      oldRuntime,
      settleSubmission,
    ).then(
      (result) => {
        if (result.committed) onCommitted(result.winner);
        else onRejected?.(result.remaining);
      },
      () => onRejected?.(snapshot(state.records)[oldLaunchId] ? oldLaunchId : undefined),
    );
  });
  return launchId;
}

type ReplacementOutcome =
  | { committed: true; winner: string }
  | { committed: false; remaining: string | undefined };

async function persistReplacement(
  oldLaunchId: string,
  launchId: string,
  requireStoredSource: boolean,
  oldSnapshot: LaunchRecord | undefined,
  oldRuntime: LaunchRuntime | undefined,
  settle: () => void,
): Promise<ReplacementOutcome> {
  if (!snapshot(state.records)[launchId]) { settle(); return { committed: false, remaining: undefined }; }
  let winner: string | undefined = launchId;
  let didCommit = false;
  let aborted = false;
  let lastStored: HomeOutboxManifest | undefined;
  let remaining: string | undefined;
  try {
    await writeManifest((manifest, stored) => {
      lastStored = stored;
      const record = snapshot(state.records)[launchId];
      const oldForgotten = Boolean(stored.forgotten?.includes(oldLaunchId));
      const oldStored = stored.launches.find((other) => other.launchId === oldLaunchId);
      if (
        !record ||
        stored.forgotten?.includes(launchId) ||
        oldForgotten ||
        (requireStoredSource && !oldStored) ||
        (oldStored !== undefined && launchAdvanced(oldStored, oldSnapshot))
      ) {
        winner = undefined;
        aborted = true;
        return false;
      }
      const forgotten = [
        ...(manifest.forgotten ?? []).filter((id) => id !== oldLaunchId),
        oldLaunchId,
      ].slice(-FORGOTTEN_CAP);
      manifest.forgotten = forgotten;
      manifest.launches = [
        ...manifest.launches.filter((other) => other.launchId !== oldLaunchId && other.launchId !== launchId),
        unwrap(record),
      ];
      if (snapshot(state).foregroundLaunchId === launchId || manifest.foregroundLaunchId === oldLaunchId) {
        manifest.foregroundLaunchId = launchId;
      }
    }, launchId, (committed) => {
      didCommit = committed;
      if (committed) {
        removedHere.add(oldLaunchId);
      } else {
        const storedOld = lastStored?.launches.find((other) => other.launchId === oldLaunchId);
        const restoreRecord = storedOld ?? oldSnapshot;
        const restoreOld =
          restoreRecord !== undefined &&
          !removedHere.has(oldLaunchId) &&
          !lastStored?.forgotten?.includes(oldLaunchId) &&
          (!aborted || storedOld !== undefined);
        if (restoreOld) {
          remaining = oldLaunchId;
        } else if (lastStored) {
          const fg = lastStored.foregroundLaunchId;
          remaining = fg && lastStored.launches.some((other) => other.launchId === fg)
            ? fg
            : lastStored.launches.at(-1)?.launchId;
        }
        // Remove the rejected/superseded replacement before clearing pendingSubmissions
        // so a later unrelated manifest write cannot publish it.
        setState((draft) => {
          delete draft.records[launchId];
          delete draft.runtime[launchId];
          if (restoreOld && restoreRecord) {
            draft.records[oldLaunchId] = unwrap(restoreRecord);
            if (oldRuntime) draft.runtime[oldLaunchId] = unwrap(oldRuntime);
            if (draft.foregroundLaunchId === launchId) draft.foregroundLaunchId = oldLaunchId;
          } else if (draft.foregroundLaunchId === launchId) {
            draft.foregroundLaunchId = remaining;
          }
        });
        if (aborted && lastStored) {
          adoptManifest(lastStored);
        }
      }
      settle();
    });
  } catch {
    return { committed: false, remaining };
  }
  if (!didCommit || aborted || !winner) return { committed: false, remaining };
  markLaunch(launchId, "local_commit");
  void outbox().sweep().catch(() => undefined);
  return { committed: true, winner };
}

/**
 * Restores a launch back to Home composition and forgets the old launch in one
 * atomic manifest transaction without staging through mutable global
 * compositionToSave. Revalidates that launchId is still present, not forgotten,
 * and not superseded by a newer revision in the stored manifest; returns false
 * if another window already edited, discarded, or replaced it, and rejects if
 * durable persistence fails.
 */
export function restoreLaunchToComposition(
  launchId: string,
  composition: CompositionRecord,
): Promise<boolean> {
  const oldSnapshot = snapshot(state.records)[launchId];
  const requireStoredSource = !pendingSubmissions.has(launchId);
  const targetComposition = unwrap(composition);
  let aborted = false;
  let lastStored: HomeOutboxManifest | undefined;
  return writeManifest((manifest, stored) => {
    lastStored = stored;
    const oldForgotten = Boolean(stored.forgotten?.includes(launchId));
    const oldStored = stored.launches.find((other) => other.launchId === launchId);
    if (
      oldForgotten ||
      (requireStoredSource && !oldStored) ||
      (oldStored !== undefined && launchAdvanced(oldStored, oldSnapshot))
    ) {
      aborted = true;
      return false;
    }
    // Write the intended composition directly into this atomic transaction so an
    // interleaved saveComposition/clear cannot drop the successor while forgetting launchId.
    manifest.composition = unwrap(targetComposition);
    const forgotten = [
      ...(manifest.forgotten ?? []).filter((id) => id !== launchId),
      launchId,
    ].slice(-FORGOTTEN_CAP);
    manifest.forgotten = forgotten;
    manifest.launches = manifest.launches.filter((other) => other.launchId !== launchId);
    if (manifest.foregroundLaunchId === launchId) manifest.foregroundLaunchId = undefined;
  }, undefined, (committed) => {
    if (committed) {
      removedHere.add(launchId);
      setState((draft) => {
        delete draft.records[launchId];
        delete draft.runtime[launchId];
        if (draft.foregroundLaunchId === launchId) draft.foregroundLaunchId = undefined;
      });
    } else if (aborted && lastStored) {
      adoptManifest(lastStored);
    }
  }).then(() => {
    if (aborted) return false;
    // Durable restore has already committed; sweep is best-effort and must not fail restore.
    void outbox().sweep().catch(() => undefined);
    return true;
  });
}

/** Triggers a reachability sweep after queued manifest writes settle. */
export async function sweepHomeOutbox(): Promise<void> {
  await launchStore.writeChain;
  await outbox().sweep();
}

/** The driver waits for the optimistic submission's outbox decision. */
export function waitForHomeSubmission(launchId: string): Promise<void> | undefined {
  return pendingSubmissions.get(launchId);
}

/** Applies a local change to one launch and schedules its durable write. */
export function updateLaunch(launchId: string, change: (record: LaunchRecord) => LaunchRecord): void {
  const current = snapshot(state.records)[launchId];
  if (!current) return;
  const next = change(current);
  if (next === current) return;
  setState((draft) => {
    reconcile({ ...next, localRevision: Math.max(next.localRevision, current.localRevision + 1) })(draft.records[launchId]!);
  });
  scheduleManifestWrite(() => undefined, launchId);
}

/** Writes the launch again, as after a failed save. */
export function persistLaunch(launchId: string): void {
  if (!snapshot(state.records)[launchId]) return;
  setLaunchRuntime(launchId, { save: "pending" });
  scheduleManifestWrite(() => undefined, launchId);
}

export function applyHostState(launchId: string, host: HomeStart): void {
  const current = snapshot(state.records)[launchId];
  if (!current) return;
  const next = withHostState(current, host);
  if (next === current) return;
  setState((draft) => { reconcile(next)(draft.records[launchId]!); });
  if (firstPromptAdmitted(next)) markLaunch(launchId, "admission");
  else if (next.hostState?.session_id && !current.hostState?.session_id) markLaunch(launchId, "binding");
  scheduleManifestWrite(() => undefined, launchId);
}

export function setLaunchRuntime(launchId: string, patch: Partial<LaunchRuntime>): void {
  if (!snapshot(state.records)[launchId]) return;
  setState((draft) => {
    draft.runtime[launchId] = { ...(draft.runtime[launchId] ?? defaultRuntime()), ...patch };
  });
}

export function clearLaunchBlocker(launchId: string): void {
  setState((draft) => {
    const runtime = draft.runtime[launchId];
    if (!runtime) return;
    delete runtime.blocker;
    delete runtime.slow;
  });
}

export function rememberHost(host: HostBinding): void {
  const { knownHost } = snapshot(state);
  if (
    !launchStore.failedStateFields.has("knownHost") &&
    knownHost?.storeId === host.storeId &&
    knownHost.personId === host.personId
  ) {
    return;
  }
  setState((draft) => { draft.knownHost = host; });
  scheduleManifestWrite((manifest) => { manifest.knownHost = host; }, undefined, "knownHost");
}

export function setForegroundLaunch(launchId: string | undefined): void {
  if (snapshot(state).foregroundLaunchId === launchId) return;
  setState((draft) => { draft.foregroundLaunchId = launchId; });
  if (launchId && pendingSubmissions.has(launchId)) return;
  scheduleManifestWrite((manifest) => { manifest.foregroundLaunchId = launchId; }, undefined, "foregroundLaunchId");
}

/** Removes the launch here and from saved state; its chat, if any, keeps its history. */
export function forgetLaunch(launchId: string): void {
  removedHere.add(launchId);
  setState((draft) => {
    delete draft.records[launchId];
    delete draft.runtime[launchId];
    if (draft.foregroundLaunchId === launchId) draft.foregroundLaunchId = undefined;
  });
  void writeManifest(() => undefined).then(() => outbox().sweep()).catch(() => undefined);
}

export type { CompositionSaveOutcome };

/** Saves the Home composition; the latest revision wins. */
export function saveComposition(
  composition: CompositionRecord,
  base: CompositionContent | null,
): Promise<CompositionSaveOutcome>;
export function saveComposition(
  composition: null,
  clearScope: {
    id?: string;
    maxRevision?: number;
    expected: CompositionContent | null;
  },
): Promise<CompositionSaveOutcome>;
export function saveComposition(
  composition: CompositionRecord | null,
  scopeOrBase:
    | CompositionContent
    | null
    | {
        id?: string;
        maxRevision?: number;
        expected: CompositionContent | null;
      },
): Promise<CompositionSaveOutcome> {
  const previous = launchStore.compositionToSave;
  const entry: PendingCompositionSave | PendingCompositionClear = composition
    ? (() => {
        const nextRecord = unwrap(composition);
        const base = scopeOrBase ? unwrap(scopeOrBase as CompositionContent) : null;
        const predecessor =
          previous?.kind === "save" &&
          previous.outcome === undefined &&
          previous.composition.id === nextRecord.id &&
          base !== null &&
          sameExactCompositionContent(previous.composition, base)
            ? previous
            : undefined;
        return {
          kind: "save" as const,
          composition: nextRecord,
          base,
          ...(predecessor ? { predecessor } : {}),
        };
      })()
    : (() => {
        const clearScope = scopeOrBase as {
          id?: string;
          maxRevision?: number;
          expected: CompositionContent | null;
        };
        const expected = clearScope.expected ? unwrap(clearScope.expected) : null;
        const predecessor =
          previous?.kind === "save" &&
          previous.outcome === undefined &&
          (clearScope.id === undefined || previous.composition.id === clearScope.id) &&
          expected !== null &&
          sameExactCompositionContent(previous.composition, expected)
            ? previous
            : undefined;
        return {
          kind: "clear" as const,
          ...(clearScope.id !== undefined ? { id: clearScope.id } : {}),
          ...(clearScope.maxRevision !== undefined ? { maxRevision: clearScope.maxRevision } : {}),
          expected,
          ...(predecessor ? { predecessor } : {}),
        };
      })();
  launchStore.compositionToSave = entry;
  return writeManifest(() => {
    if (entry.outcome !== undefined && launchStore.compositionToSave === undefined) {
      return false;
    }
  }).then(() => entry.outcome ?? { status: "superseded" });
}

/**
 * Clears the stored composition only when its id matches, its revision is at
 * or below maxRevision, and its exact content still matches expected, without
 * touching the waiting compositionToSave slot.
 */
export function clearCompositionIfUnchanged(
  id: string,
  maxRevision: number,
  expected: CompositionContent,
): Promise<void> {
  return writeManifest((next) => {
    clearCompositionMatching(next, id, maxRevision, (stored) =>
      sameExactCompositionContent(stored, expected),
    );
  });
}

/** Drops any queued save for a composition that was just handed off to a launch. */
export function discardPendingCompositionSave(
  compositionId: string,
  maxRevision: number,
  lastStoredBase?: CompositionContent | null,
): void {
  if (lastStoredBase) {
    launchStore.takenCompositionBases.set(`${compositionId}:${maxRevision}`, unwrap(lastStoredBase));
  }
  const pending = launchStore.compositionToSave;
  if (!pending) return;
  if (pending.kind === "save" && pending.composition.id === compositionId && pending.composition.revision <= maxRevision) {
    launchStore.compositionToSave = undefined;
  } else if (pending.kind === "clear" && pending.id === compositionId && (pending.maxRevision ?? Infinity) <= maxRevision) {
    launchStore.compositionToSave = undefined;
  }
}

/** Attachment bytes this window still holds in memory, by item id. */

/**
 * Keeps a chip's bytes in memory for this session and copies them into the
 * outbox. Launches naming the item become ready once the copy is durable.
 */
export async function stageLaunchBytes(itemId: string, bytes: Blob): Promise<void> {
  heldBytes.set(itemId, bytes);
  // Wait for any queued manifest write naming itemId so cross-window sweeps see it first.
  await launchStore.writeChain;
  await outbox().putBlob(itemId, bytes);
  for (const record of Object.values(snapshot(state.records))) {
    if (!record.chips.some((chip) => chip.kind === "bytes" && chip.itemId === itemId && chip.snapshot !== "ready")) continue;
    updateLaunch(record.launchId, (r) => ({
      ...r,
      chips: r.chips.map((chip) => chip.kind === "bytes" && chip.itemId === itemId ? { ...chip, snapshot: "ready" } : chip),
    }));
  }
}

export async function readLaunchBytes(itemId: string): Promise<Blob | undefined> {
  return heldBytes.get(itemId) ?? await outbox().readBlob(itemId);
}

export function fingerprintPath(path: string) {
  return outbox().fingerprint(path).catch(() => undefined);
}

const HOME_STATE_SAVE_NOTICE_CODE = "home_state_save_failed";

/** Runs a fire-and-forget manifest write and routes any failure without an unhandled rejection. */
function scheduleManifestWrite(
  extra: (manifest: HomeOutboxManifest, stored: HomeOutboxManifest) => boolean | void,
  savingLaunchId?: string,
  fieldKey?: string,
): void {
  void writeManifest(extra, savingLaunchId).then(
    () => {
      if (!savingLaunchId) {
        if (fieldKey) launchStore.failedStateFields.delete(fieldKey);
        if (launchStore.failedStateFields.size === 0) {
          withdrawNotice(HOME_STATE_SAVE_NOTICE_CODE, APP_SCOPE);
        }
      }
    },
    (error: unknown) => {
      if (savingLaunchId) return;
      if (fieldKey) launchStore.failedStateFields.add(fieldKey);
      const message = error instanceof Error ? error.message.trim() : String(error).trim();
      publishNotice(
        {
          code: HOME_STATE_SAVE_NOTICE_CODE,
          title: "Home state could not be saved",
          message: message || "Storage could not be updated.",
          suggestedAction: "Changes stay in memory while this window is open.",
        },
        APP_SCOPE,
      );
    },
  );
}

function resolveCommittedCompositionOutcome(
  pending: PendingCompositionWrite,
  finalComposition: CompositionRecord | undefined,
): CompositionSaveOutcome {
  if (pending.kind === "save") {
    if (finalComposition === pending.composition) {
      return { status: "saved" };
    }
    if (finalComposition !== undefined) {
      return { status: "refused", stored: unwrap(finalComposition) };
    }
    return { status: "superseded" };
  }
  return finalComposition === undefined
    ? { status: "saved" }
    : { status: "refused", stored: unwrap(finalComposition) };
}

/**
 * Merges this window's records into the stored manifest and commits it
 * against the revision it read. Records keep whichever copy has the higher
 * local revision, so a late write never replaces a newer one.
 */
function writeManifest(
  extra: (manifest: HomeOutboxManifest, stored: HomeOutboxManifest) => boolean | void,
  savingLaunchId?: string,
  settle?: (committed: boolean) => void,
): Promise<void> {
  const run = async (): Promise<boolean> => {
    for (let attempt = 0; attempt < 8; attempt++) {
      const stored = await outbox().read();
      const composition = launchStore.compositionToSave;
      const next = mergeManifest(stored);
      if (extra(next, stored) === false) {
        return false;
      }
      const outcome = await outbox().commit(next, stored.revision);
      if (outcome.committed) {
        if (composition) {
          composition.outcome = resolveCommittedCompositionOutcome(composition, next.composition);
        }
        if (launchStore.compositionToSave === composition) launchStore.compositionToSave = undefined;
        adoptManifest(outcome.manifest);
        return true;
      }
    }
    throw new Error("Saved Home ideas kept changing in another window.");
  };
  const write = launchStore.writeChain.then(run).then(
    (committed) => { settle?.(committed); },
    (error: unknown) => { settle?.(false); throw error; },
  );
  launchStore.writeChain = write.catch(() => undefined);
  return write.then(
    () => { if (savingLaunchId) setLaunchRuntime(savingLaunchId, { save: "saved", saveError: undefined }); },
    (error: unknown) => {
      if (savingLaunchId) {
        setLaunchRuntime(savingLaunchId, {
          save: "failed",
          saveError: error instanceof Error ? error.message : String(error),
        });
      }
      throw error;
    },
  );
}

function mergeManifest(stored: HomeOutboxManifest): HomeOutboxManifest {
  const forgotten = [...(stored.forgotten ?? []).filter((id) => !removedHere.has(id)), ...removedHere].slice(-FORGOTTEN_CAP);
  const gone = new Set(forgotten);
  const byId = new Map(stored.launches.map((record) => [record.launchId, record]));
  for (const id of gone) byId.delete(id);
  for (const record of Object.values(snapshot(state.records))) {
    if (gone.has(record.launchId) || pendingSubmissions.has(record.launchId)) continue;
    const other = byId.get(record.launchId);
    if (!other || other.localRevision < record.localRevision ||
      (other.localRevision === record.localRevision && (other.hostState?.revision ?? 0) < (record.hostState?.revision ?? 0))) {
      byId.set(record.launchId, structuredClone(unwrap(record)));
    }
  }
  const next: HomeOutboxManifest = { ...stored, launches: [...byId.values()], ...(forgotten.length ? { forgotten } : {}) };
  if (launchStore.compositionToSave !== undefined) {
    const pending = launchStore.compositionToSave;
    if (pending.kind === "save") {
      const effectiveBase = resolveEffectiveBase(pending);
      const baseMatchesStored =
        stored.composition !== undefined &&
        effectiveBase !== null &&
        sameExactCompositionContent(stored.composition, effectiveBase);
      const alreadyStored =
        stored.composition !== undefined &&
        sameExactCompositionContent(stored.composition, pending.composition);
      const stale =
        stored.composition?.id === pending.composition.id &&
        (stored.composition.revision > pending.composition.revision ||
          (!baseMatchesStored && !alreadyStored));
      if (!stale) {
        next.composition = pending.composition;
      }
    } else {
      const effectiveExpected = resolveEffectiveExpected(pending);
      if (stored.composition === undefined) {
        next.composition = undefined;
      } else if (pending.id === undefined && effectiveExpected === null) {
        next.composition = undefined;
      } else if (
        (pending.id === undefined || stored.composition.id === pending.id) &&
        (pending.maxRevision === undefined || stored.composition.revision <= pending.maxRevision) &&
        effectiveExpected !== null &&
        sameExactCompositionContent(stored.composition, effectiveExpected)
      ) {
        next.composition = undefined;
      }
    }
  }
  return next;
}

function adoptManifest(manifest: HomeOutboxManifest): void {
  const gone = new Set(manifest.forgotten ?? []);
  setState((draft) => {
    for (const id of Object.keys(draft.records)) {
      if (!gone.has(id)) continue;
      delete draft.records[id];
      delete draft.runtime[id];
    }
    for (const record of manifest.launches) {
      if (removedHere.has(record.launchId)) continue;
      const mine = draft.records[record.launchId];
      if (
        mine &&
        (mine.localRevision > record.localRevision ||
          (mine.localRevision === record.localRevision &&
            (mine.hostState?.revision ?? 0) >= (record.hostState?.revision ?? 0) &&
            sameLaunchContent(mine, record)))
      ) {
        continue;
      }
      if (mine) reconcile(record)(mine);
      else draft.records[record.launchId] = record;
      draft.runtime[record.launchId] ??= { ...defaultRuntime(), save: "saved" };
    }
  });
}

function unwrap<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

/** Chips that block sending until the person chooses again or removes them. */
export function launchAttachmentBlockers(record: LaunchRecord): string[] {
  return chipsNeedingAction(record.chips).map((chip) => chip.itemId);
}
