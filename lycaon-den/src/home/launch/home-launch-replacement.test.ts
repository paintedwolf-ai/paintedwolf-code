import { createRoot, flush } from "solid-js";
import { IDBFactory } from "fake-indexeddb";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createHomeComposition } from "../home-composition.ts";
import { intakeHomeIdeaDrop } from "../idea-attachments.ts";
import { createHomeLaunchController } from "../../components/shell/home-launch-controller.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { emptyManifest, type HomeOutboxManifest, type LaunchRecord } from "./home-launch-model.ts";
import { homeOutbox } from "./home-outbox.ts";
import { launchStore } from "./home-launch-state.ts";
import {
  forgetLaunch,
  homeLaunches,
  loadHomeLaunches,
  readLaunchBytes,
  rememberHost,
  replaceHomeLaunch,
  restoreLaunchToComposition,
  saveComposition,
  submitHomeLaunch,
} from "./home-launches.ts";

const host = vi.hoisted(() => ({
  invoke: vi.fn(),
  native: vi.fn(),
  paintCallbacks: [] as Array<() => void>,
  holdPaint: true,
}));

vi.mock("@tauri-apps/api/core", () => ({ invoke: host.invoke }));
vi.mock("../../platform/runtime.ts", () => ({ isTauriRuntime: host.native }));
vi.mock("../../platform/connection/app-connection.ts", () => ({ getLycaonClient: () => null }));
vi.mock("./home-launch-driver.ts", () => ({
  configureLaunchDriver: vi.fn(),
  driveLaunch: vi.fn(),
  haltLaunch: vi.fn(),
  wakeLaunch: vi.fn(),
}));
vi.mock("../../ui/surface-reveal.ts", () => ({
  afterPaint: (run: () => void) => {
    if (host.holdPaint) {
      host.paintCallbacks.push(run);
      return () => {
        const idx = host.paintCallbacks.indexOf(run);
        if (idx >= 0) host.paintCallbacks.splice(idx, 1);
      };
    }
    run();
    return () => undefined;
  },
}));

function flushPaintCallbacks(): void {
  while (host.paintCallbacks.length > 0) {
    const fn = host.paintCallbacks.shift();
    fn?.();
  }
}

function resetLaunchStore(): void {
  launchStore.setState((draft) => {
    draft.loaded = false;
    draft.records = {};
    draft.runtime = {};
    draft.knownHost = undefined;
    draft.foregroundLaunchId = undefined;
  });
  launchStore.removedHere.clear();
  launchStore.pendingSubmissions.clear();
  launchStore.heldBytes.clear();
  launchStore.compositionToSave = undefined;
  launchStore.writeChain = Promise.resolve();
}

function installNativeHomeOutboxMock(options?: { failNextCommit?: boolean }) {
  let manifest: HomeOutboxManifest | null = null;
  const blobs = new Map<string, Uint8Array>();
  let failNextCommit = options?.failNextCommit ?? false;
  let failSweeps = false;
  let onNextRead: (() => Promise<void> | void) | undefined;
  let onNextCommit: (() => Promise<void> | void) | undefined;
  let onNextPutBlob: (() => Promise<void> | void) | undefined;
  const sweepCalls: Array<{ reachableIds: string[]; expectedRevision: number; removed: number }> = [];
  const committedManifests: HomeOutboxManifest[] = [];

  host.native.mockReturnValue(true);
  host.invoke.mockImplementation(async (cmd: string, args?: unknown, reqOptions?: { headers?: Record<string, string> }) => {
    switch (cmd) {
      case "read_home_outbox": {
        const hook = onNextRead;
        onNextRead = undefined;
        if (hook) await hook();
        return manifest ? structuredClone(manifest) : null;
      }
      case "commit_home_outbox": {
        const hook = onNextCommit;
        onNextCommit = undefined;
        if (hook) await hook();
        if (failNextCommit) {
          throw new Error("outbox commit rejected");
        }
        const { manifest: next, expectedRevision } = args as { manifest: HomeOutboxManifest; expectedRevision: number };
        const currentRev = manifest?.revision ?? 0;
        if (currentRev !== expectedRevision) {
          return { committed: false, manifest: manifest ? structuredClone(manifest) : null };
        }
        manifest = { ...structuredClone(next), format: 1, revision: expectedRevision + 1 };
        committedManifests.push(structuredClone(manifest));
        return { committed: true, manifest: structuredClone(manifest) };
      }
      case "put_home_outbox_blob": {
        const hook = onNextPutBlob;
        onNextPutBlob = undefined;
        if (hook) await hook();
        const itemId = reqOptions?.headers?.["x-home-item"];
        if (!itemId) throw new Error("missing x-home-item");
        blobs.set(itemId, new Uint8Array(args as Uint8Array));
        return undefined;
      }
      case "read_home_outbox_blob": {
        const { itemId } = args as { itemId: string };
        const bytes = blobs.get(itemId);
        if (!bytes) throw Object.assign(new Error("missing"), { code: "missing" });
        return bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
      }
      case "sweep_home_outbox": {
        if (failSweeps) {
          throw new Error("sweep io error");
        }
        const { reachableIds, expectedRevision } = args as { reachableIds: string[]; expectedRevision: number };
        const currentRev = manifest?.revision ?? 0;
        let removed = 0;
        if (currentRev === expectedRevision) {
          const keep = new Set(reachableIds);
          for (const key of [...blobs.keys()]) {
            if (!keep.has(key)) {
              blobs.delete(key);
              removed += 1;
            }
          }
        }
        sweepCalls.push({ reachableIds: [...reachableIds], expectedRevision, removed });
        return removed;
      }
      default:
        throw new Error(`unexpected invoke: ${cmd}`);
    }
  });

  return {
    manifest: () => manifest,
    hasBlob: (id: string) => blobs.has(id),
    sweepCalls: () => sweepCalls,
    committedManifests: () => committedManifests,
    setFailCommits: (fail: boolean) => { failNextCommit = fail; },
    setFailSweeps: (fail: boolean) => { failSweeps = fail; },
    setOnNextRead: (hook: (() => Promise<void> | void) | undefined) => { onNextRead = hook; },
    setOnNextCommit: (hook: (() => Promise<void> | void) | undefined) => { onNextCommit = hook; },
    setOnNextPutBlob: (hook: (() => Promise<void> | void) | undefined) => { onNextPutBlob = hook; },
    commitExternal: (next: HomeOutboxManifest) => {
      manifest = { ...structuredClone(next), format: 1, revision: (manifest?.revision ?? 0) + 1 };
      return manifest;
    },
  };
}

function makeFailedLaunch(launchId: string, itemId: string): LaunchRecord {
  return {
    launchId,
    localRevision: 1,
    createdAt: 1000,
    compositionId: "comp-1",
    compositionRevision: 1,
    text: "Fix workspace setup",
    mode: "agent",
    chips: [
      {
        kind: "bytes",
        itemId,
        name: "notes.txt",
        mime: "text/plain",
        byteLength: 21,
        snapshot: "ready",
      },
    ],
    intent: "send",
    promptOperationId: launchId,
    hostState: {
      launch_id: launchId,
      phase: "failed",
      revision: 2,
      first_prompt: { operation_id: launchId, admitted: false },
      failure: {
        code: "project_create_failed",
        resumable: false,
      },
    },
  };
}

async function flushMicrotasks(): Promise<void> {
  for (let i = 0; i < 8; i += 1) {
    await Promise.resolve();
  }
}

beforeEach(() => {
  host.invoke.mockReset();
  host.native.mockReset();
  host.paintCallbacks.length = 0;
  host.holdPaint = true;
  resetLaunchStore();
});

afterEach(() => {
  vi.unstubAllGlobals();
  resetLaunchStore();
});

describe("atomic home launch replacement and intake sweep safety", () => {
  it("preserves sole byte chip across held afterPaint and sweep on native outbox mock and reloads cleanly without heldBytes", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const itemId = "0b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c11";
    const orphanId = "9b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c99";
    const oldLaunchId = "launch-failed-native";

    await outbox.putBlob(itemId, new Blob(["sole-attachment-bytes"]));
    await outbox.putBlob(orphanId, new Blob(["unrelated-orphan"]));
    await outbox.commit({ ...emptyManifest(), launches: [makeFailedLaunch(oldLaunchId, itemId)] }, 0);
    await loadHomeLaunches();

    const oldRecord = launchStore.state.records[oldLaunchId]!;
    const committedIds: string[] = [];
    const replacementId = replaceHomeLaunch(
      oldLaunchId,
      {
        text: oldRecord.text,
        mode: oldRecord.mode,
        chips: oldRecord.chips,
        compositionId: "comp-replacement",
        compositionRevision: 1,
      },
      (winner) => committedIds.push(winner),
    );

    // Before afterPaint fires, old manifest is still durable and a concurrent sweep keeps the sole blob.
    await outbox.sweep();
    expect(bridge.manifest()?.launches.map((l) => l.launchId)).toEqual([oldLaunchId]);
    expect(bridge.hasBlob(itemId)).toBe(true);
    expect(bridge.hasBlob(orphanId)).toBe(false);
    expect(committedIds).toEqual([]);

    // Release afterPaint: atomic CAS commits replacement and forgets old launch in one revision.
    flushPaintCallbacks();
    await launchStore.writeChain;
    await flushMicrotasks();

    expect(committedIds).toEqual([replacementId]);
    expect(bridge.manifest()?.revision).toBe(2);
    expect(bridge.manifest()?.launches.map((l) => l.launchId)).toEqual([replacementId]);
    expect(bridge.manifest()?.forgotten).toContain(oldLaunchId);
    expect(bridge.hasBlob(itemId)).toBe(true);

    // Reload without heldBytes: durable bytes survive restart.
    resetLaunchStore();
    await loadHomeLaunches();
    expect(launchStore.state.records[replacementId]?.chips[0]?.itemId).toBe(itemId);
    expect(await (await readLaunchBytes(itemId))?.text()).toBe("sole-attachment-bytes");
  });

  it("preserves sole byte chip across held afterPaint and sweep on browser IndexedDB and reloads without heldBytes", async () => {
    host.native.mockReturnValue(false);
    const indexedDB = new IDBFactory();
    vi.stubGlobal("indexedDB", indexedDB);
    const outbox = homeOutbox();
    const itemId = "1b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c22";
    const oldLaunchId = "launch-failed-browser";

    await outbox.putBlob(itemId, new Blob(["browser-sole-bytes"]));
    await outbox.commit({ ...emptyManifest(), launches: [makeFailedLaunch(oldLaunchId, itemId)] }, 0);
    await loadHomeLaunches();

    const oldRecord = launchStore.state.records[oldLaunchId]!;
    const committedIds: string[] = [];
    let resolveCommitted!: () => void;
    const committedDone = new Promise<void>((resolve) => {
      resolveCommitted = resolve;
    });
    const replacementId = replaceHomeLaunch(
      oldLaunchId,
      {
        text: oldRecord.text,
        mode: oldRecord.mode,
        chips: oldRecord.chips,
        compositionId: "comp-browser-replacement",
        compositionRevision: 1,
      },
      (winner) => {
        committedIds.push(winner);
        resolveCommitted();
      },
    );

    // Sweep while replacement is still held in afterPaint: old launch keeps itemId reachable.
    await outbox.sweep();
    expect(await (await outbox.readBlob(itemId))?.text()).toBe("browser-sole-bytes");
    expect(committedIds).toEqual([]);

    // Release afterPaint: await observable CAS commit callback, write chain, and post-commit sweep.
    flushPaintCallbacks();
    await committedDone;
    await launchStore.writeChain;
    await outbox.sweep();

    expect(committedIds).toEqual([replacementId]);
    resetLaunchStore();
    await loadHomeLaunches();
    expect(launchStore.state.records[replacementId]?.chips[0]?.itemId).toBe(itemId);
    expect(await (await readLaunchBytes(itemId))?.text()).toBe("browser-sole-bytes");
  });

  it("preserves old reachable manifest and does not report committed replacement when CAS commit rejects", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const itemId = "2b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c33";
    const oldLaunchId = "launch-cas-reject";

    await outbox.putBlob(itemId, new Blob(["must-survive-failure"]));
    await outbox.commit({ ...emptyManifest(), launches: [makeFailedLaunch(oldLaunchId, itemId)] }, 0);
    await loadHomeLaunches();

    bridge.setFailCommits(true);
    const oldRecord = launchStore.state.records[oldLaunchId]!;
    const committedIds: string[] = [];
    replaceHomeLaunch(
      oldLaunchId,
      {
        text: oldRecord.text,
        mode: oldRecord.mode,
        chips: oldRecord.chips,
        compositionId: "comp-fail",
        compositionRevision: 1,
      },
      (winner) => committedIds.push(winner),
    );

    flushPaintCallbacks();
    await launchStore.writeChain;
    await flushMicrotasks();

    // Rejection never reports replacement as committed and leaves old manifest + sole blob intact.
    expect(committedIds).toEqual([]);
    expect(bridge.manifest()?.launches.map((l) => l.launchId)).toEqual([oldLaunchId]);
    await outbox.sweep();
    expect(bridge.hasBlob(itemId)).toBe(true);

    resetLaunchStore();
    await loadHomeLaunches();
    expect(launchStore.state.records[oldLaunchId]?.chips[0]?.itemId).toBe(itemId);
    expect(await (await readLaunchBytes(itemId))?.text()).toBe("must-survive-failure");
  });

  it("preserves sole byte chip when restoring a launch back to Home composition", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const itemId = "3b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c44";
    const oldLaunchId = "launch-restore-home";

    await outbox.putBlob(itemId, new Blob(["restored-to-home"]));
    await outbox.commit({ ...emptyManifest(), launches: [makeFailedLaunch(oldLaunchId, itemId)] }, 0);
    await loadHomeLaunches();

    const oldRecord = launchStore.state.records[oldLaunchId]!;
    await restoreLaunchToComposition(oldLaunchId, {
      id: "comp-restored",
      revision: 1,
      text: oldRecord.text,
      mode: oldRecord.mode,
      chips: oldRecord.chips,
      updatedAt: 2000,
    });

    expect(bridge.manifest()?.launches).toEqual([]);
    expect(bridge.manifest()?.composition?.chips[0]?.itemId).toBe(itemId);
    expect(bridge.hasBlob(itemId)).toBe(true);

    resetLaunchStore();
    const loaded = await loadHomeLaunches();
    expect(loaded.composition?.chips[0]?.itemId).toBe(itemId);
    expect(await (await readLaunchBytes(itemId))?.text()).toBe("restored-to-home");
  });

  it("still reclaims unreferenced bytes on a legitimate discard without replacement", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const orphanId = "4b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c55";
    const oldLaunchId = "launch-true-discard";

    await outbox.putBlob(orphanId, new Blob(["discard-me"]));
    await outbox.commit({ ...emptyManifest(), launches: [makeFailedLaunch(oldLaunchId, orphanId)] }, 0);
    await loadHomeLaunches();

    forgetLaunch(oldLaunchId);
    await launchStore.writeChain;
    await flushMicrotasks();

    expect(bridge.manifest()?.launches).toEqual([]);
    expect(bridge.hasBlob(orphanId)).toBe(false);
    await expect(outbox.readBlob(orphanId)).resolves.toBeUndefined();
  });

  it("commits composition manifest before staging intake bytes so concurrent sweeps preserve them and removal cleans up", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const intakeItemId = "5b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c66";

    let dispose!: () => void;
    let composition!: ReturnType<typeof createHomeComposition>;
    createRoot((end) => {
      dispose = end;
      composition = createHomeComposition({ mode: () => "agent" });
    });

    try {
      const file = new File(["fresh-intake-bytes"], "diagram.png", { type: "image/png" });
      composition.setAttachments([
        {
          id: intakeItemId,
          kind: "web-file",
          name: "diagram.png",
          file,
          mime: "image/png",
          byteLength: file.size,
        },
      ]);

      // Wait for manifest commit + putBlob to complete even while afterPaint is held.
      await launchStore.writeChain;
      await vi.waitFor(() => expect(bridge.hasBlob(intakeItemId)).toBe(true));

      // Another window's sweep sees intakeItemId in manifest.composition and preserves its bytes.
      await outbox.sweep();
      expect(bridge.manifest()?.composition?.chips[0]?.itemId).toBe(intakeItemId);
      expect(bridge.hasBlob(intakeItemId)).toBe(true);

      // Reload without heldBytes: intake bytes survive restart.
      resetLaunchStore();
      const loaded = await loadHomeLaunches();
      expect(loaded.composition?.chips[0]?.itemId).toBe(intakeItemId);
      expect(await (await readLaunchBytes(intakeItemId))?.text()).toBe("fresh-intake-bytes");

      // Clearing attachments and flushing afterPaint drops reachability so sweep reclaims with zero leak.
      composition.clearAttachments();
      await flushMicrotasks();
      flushPaintCallbacks();
      await launchStore.writeChain;
      await flushMicrotasks();
      await outbox.sweep();
      expect(bridge.hasBlob(intakeItemId)).toBe(false);
    } finally {
      dispose();
    }
  });

  it("aborts second window replacement when another window already replaced the old launch so only one successor drives", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const itemId = "6b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c77";
    const oldLaunchId = "launch-race-source";

    await outbox.putBlob(itemId, new Blob(["shared-race-bytes"]));
    await outbox.commit({ ...emptyManifest(), launches: [makeFailedLaunch(oldLaunchId, itemId)] }, 0);
    await loadHomeLaunches();

    const oldRecord = launchStore.state.records[oldLaunchId]!;
    const windowBDriven: string[] = [];
    const windowBReplacement = replaceHomeLaunch(
      oldLaunchId,
      {
        text: oldRecord.text,
        mode: oldRecord.mode,
        chips: oldRecord.chips,
        compositionId: "comp-win-b",
        compositionRevision: 1,
      },
      (winner) => windowBDriven.push(winner),
    );

    // Window A wins CAS before Window B commits: replaces oldLaunchId with launch-win-a and forgets oldLaunchId.
    const winALaunch: LaunchRecord = {
      ...makeFailedLaunch("launch-win-a", itemId),
      hostState: undefined,
    };
    bridge.commitExternal({
      format: 1,
      revision: 1,
      launches: [winALaunch],
      forgotten: [oldLaunchId],
      foregroundLaunchId: "launch-win-a",
    });

    flushPaintCallbacks();
    await launchStore.writeChain;
    await flushMicrotasks();

    // Window B revalidated against stored manifest, saw oldLaunchId forgotten, aborted without committing or driving.
    expect(windowBDriven).toEqual([]);
    expect(bridge.manifest()?.launches.map((l) => l.launchId)).toEqual(["launch-win-a"]);
    expect(launchStore.state.records[windowBReplacement]).toBeUndefined();
    expect(bridge.hasBlob(itemId)).toBe(true);
  });

  it("refuses stale editOnHome after another window discarded or replaced the old launch", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const itemId = "7b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c88";
    const oldLaunchId = "launch-stale-edit";

    await outbox.putBlob(itemId, new Blob(["stale-edit-bytes"]));
    await outbox.commit({ ...emptyManifest(), launches: [makeFailedLaunch(oldLaunchId, itemId)] }, 0);
    await loadHomeLaunches();

    // Another window discards oldLaunchId and sweeps its blob.
    bridge.commitExternal({
      format: 1,
      revision: 1,
      launches: [],
      forgotten: [oldLaunchId],
    });
    await outbox.sweep();
    expect(bridge.hasBlob(itemId)).toBe(false);

    const restored = await restoreLaunchToComposition(oldLaunchId, {
      id: "comp-stale",
      revision: 1,
      text: "Should not restore",
      mode: "agent",
      chips: makeFailedLaunch(oldLaunchId, itemId).chips,
      updatedAt: 3000,
    });

    expect(restored).toBe(false);
    expect(bridge.manifest()?.composition).toBeUndefined();
  });

  it("still allows replacing a legitimately local-only launch that has not persisted yet", async () => {
    const bridge = installNativeHomeOutboxMock();
    const localLaunchId = submitHomeLaunch(
      {
        text: "Local only before paint",
        mode: "agent",
        chips: [],
        compositionId: "comp-local-1",
        compositionRevision: 1,
      },
      () => undefined,
    );

    const driven: string[] = [];
    const replacementId = replaceHomeLaunch(
      localLaunchId,
      {
        text: "Replaced local only",
        mode: "agent",
        chips: [],
        compositionId: "comp-local-2",
        compositionRevision: 1,
      },
      (winner) => driven.push(winner),
    );

    flushPaintCallbacks();
    await launchStore.writeChain;
    await flushMicrotasks();

    expect(driven).toEqual([replacementId]);
    expect(bridge.manifest()?.launches.map((l) => l.launchId)).toEqual([replacementId]);
  });

  it("commits intended composition successor even when another saveComposition/clear interleaves during delayed read", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const itemId = "8b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c99";
    const oldLaunchId = "launch-interleave-restore";

    await outbox.putBlob(itemId, new Blob(["interleaved-bytes"]));
    await outbox.commit({ ...emptyManifest(), launches: [makeFailedLaunch(oldLaunchId, itemId)] }, 0);
    await loadHomeLaunches();

    let releaseRead!: () => void;
    bridge.setOnNextRead(
      () =>
        new Promise<void>((resolve) => {
          releaseRead = resolve;
        }),
    );

    const restorePromise = restoreLaunchToComposition(oldLaunchId, {
      id: "comp-intended",
      revision: 1,
      text: "Intended successor",
      mode: "agent",
      chips: makeFailedLaunch(oldLaunchId, itemId).chips,
      updatedAt: 4000,
    });
    await flushMicrotasks();

    // Interleave a clear while restoreLaunchToComposition's read is delayed.
    const clearPromise = saveComposition(null, { expected: null });
    releaseRead();

    await expect(restorePromise).resolves.toBe(true);
    await clearPromise;
    // Prove the commit that removed oldLaunchId simultaneously committed its intended composition successor.
    const removeCommit = bridge
      .committedManifests()
      .find((m) => m.forgotten?.includes(oldLaunchId));
    expect(removeCommit).toBeDefined();
    expect(removeCommit?.composition?.id).toBe("comp-intended");
    expect(removeCommit?.composition?.chips[0]?.itemId).toBe(itemId);

    // And on rejection, restoreLaunchToComposition rejects without dropping oldLaunchId from durable state.
    const rejectId = "launch-reject-restore";
    await outbox.commit({ ...emptyManifest(), launches: [makeFailedLaunch(rejectId, itemId)] }, bridge.manifest()!.revision);
    await loadHomeLaunches();
    bridge.setFailCommits(true);
    await expect(
      restoreLaunchToComposition(rejectId, {
        id: "comp-reject",
        revision: 1,
        text: "Rejected edit",
        mode: "agent",
        chips: makeFailedLaunch(rejectId, itemId).chips,
        updatedAt: 5000,
      }),
    ).rejects.toThrow("outbox commit rejected");
    expect(bridge.manifest()?.launches.map((l) => l.launchId)).toEqual([rejectId]);
    expect(launchStore.state.records[rejectId]?.launchId).toBe(rejectId);
  });

  it("ensures a later unrelated manifest write never publishes a rejected startAgain replacement after pendingSubmissions clears", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const itemId = "ab6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7caa";
    const oldLaunchId = "launch-reject-unrelated";

    await outbox.putBlob(itemId, new Blob(["stay-on-old"]));
    await outbox.commit({ ...emptyManifest(), launches: [makeFailedLaunch(oldLaunchId, itemId)] }, 0);
    await loadHomeLaunches();

    bridge.setFailCommits(true);
    const oldRecord = launchStore.state.records[oldLaunchId]!;
    const driven: string[] = [];
    const rejectedId = replaceHomeLaunch(
      oldLaunchId,
      {
        text: oldRecord.text,
        mode: oldRecord.mode,
        chips: oldRecord.chips,
        compositionId: "comp-rejected",
        compositionRevision: 1,
      },
      (winner) => driven.push(winner),
    );

    flushPaintCallbacks();
    await launchStore.writeChain;
    await flushMicrotasks();

    expect(driven).toEqual([]);
    expect(launchStore.pendingSubmissions.has(rejectedId)).toBe(false);
    expect(launchStore.state.records[rejectedId]).toBeUndefined();

    // Re-enable commits and perform a later unrelated write: rejected replacement must NOT appear.
    bridge.setFailCommits(false);
    rememberHost({ storeId: "store-1", personId: "person-1" });
    await launchStore.writeChain;
    await flushMicrotasks();

    expect(bridge.manifest()?.launches.map((l) => l.launchId)).toEqual([oldLaunchId]);
    expect(bridge.manifest()?.launches.some((l) => l.launchId === rejectedId)).toBe(false);
    expect(bridge.hasBlob(itemId)).toBe(true);
  });

  it("retries staging an intake byte chip after a failed first save on subsequent edit and reclaims delayed putBlob after clear", async () => {
    const bridge = installNativeHomeOutboxMock();
    const retryItemId = "bb6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7cbb";
    const delayedItemId = "cb6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7ccc";

    let dispose!: () => void;
    let composition!: ReturnType<typeof createHomeComposition>;
    createRoot((end) => {
      dispose = end;
      composition = createHomeComposition({ mode: () => "agent" });
    });

    try {
      // First save fails: retryItemId must NOT be permanently marked staged.
      bridge.setFailCommits(true);
      const file = new File(["retry-after-fail"], "retry.txt", { type: "text/plain" });
      composition.setAttachments([
        {
          id: retryItemId,
          kind: "web-file",
          name: "retry.txt",
          file,
          mime: "text/plain",
          byteLength: file.size,
        },
      ]);
      await flushMicrotasks();
      await launchStore.writeChain;
      await flushMicrotasks();
      expect(bridge.hasBlob(retryItemId)).toBe(false);

      // Next edit succeeds: retryItemId is saved in manifest and staged durably.
      bridge.setFailCommits(false);
      composition.setText("Follow-up edit triggers retry");
      await vi.waitFor(() => {
        expect(bridge.manifest()?.composition?.chips[0]?.itemId).toBe(retryItemId);
        expect(bridge.hasBlob(retryItemId)).toBe(true);
      });

      resetLaunchStore();
      await loadHomeLaunches();
      expect(await (await readLaunchBytes(retryItemId))?.text()).toBe("retry-after-fail");

      // Now test clearAttachments BEFORE a delayed putBlob completes: delayed blob is reclaimed.
      let releasePut: (() => void) | undefined;
      bridge.setOnNextPutBlob(
        () =>
          new Promise<void>((resolve) => {
            releasePut = resolve;
          }),
      );
      const delayedFile = new File(["delayed-orphan"], "delayed.txt", { type: "text/plain" });
      composition.clearAttachments();
      composition.setText("");
      await flushMicrotasks();
      flushPaintCallbacks();
      await launchStore.writeChain;

      composition.setAttachments([
        {
          id: delayedItemId,
          kind: "web-file",
          name: "delayed.txt",
          file: delayedFile,
          mime: "text/plain",
          byteLength: delayedFile.size,
        },
      ]);
      await vi.waitFor(() => expect(releasePut).toBeDefined());

      // Clear before delayed putBlob resolves.
      composition.clearAttachments();
      await flushMicrotasks();
      flushPaintCallbacks();
      await launchStore.writeChain;

      // Release delayed putBlob -> wait for both putBlob write and post-put sweep before asserting removal.
      const sweepsBefore = bridge.sweepCalls().length;
      releasePut!();
      await vi.waitFor(() => {
        expect(bridge.sweepCalls().length).toBeGreaterThan(sweepsBefore);
        expect(bridge.hasBlob(delayedItemId)).toBe(false);
      });
    } finally {
      dispose();
    }
  });

  it("preserves original intake bytes on immediate submit while initial saveComposition is delayed and reloads without heldBytes", async () => {
    const bridge = installNativeHomeOutboxMock();

    let dispose!: () => void;
    let composition!: ReturnType<typeof createHomeComposition>;
    let controller!: ReturnType<typeof createHomeLaunchController>;
    createRoot((end) => {
      dispose = end;
      composition = createHomeComposition({ mode: () => "agent" });
      controller = createHomeLaunchController({
        shell: createShellStore("connected"),
        appStore: createAppStore(),
        recents: createRecentsStore(),
        showProjects: vi.fn(),
        resumeSession: vi.fn(async () => undefined),
      });
    });

    try {
      let releaseInitialSave: (() => void) | undefined;
      bridge.setOnNextCommit(
        () =>
          new Promise<void>((resolve) => {
            releaseInitialSave = resolve;
          }),
      );

      const file = new File(["immediate-submit-bytes"], "urgent.txt", { type: "text/plain" });
      const added = await intakeHomeIdeaDrop([{ source: "file", file }], []);
      expect(added).toHaveLength(1);
      expect(added[0]?.kind).toBe("web-file");
      const itemId = added[0]!.id;

      composition.setText("Ship immediately");
      composition.setAttachments(added);
      await vi.waitFor(() => expect(releaseInitialSave).toBeDefined());

      // Submit immediately BEFORE the initial saveComposition resolves.
      const frozen = composition.take();
      const launchId = controller.submit({ ...frozen, mode: "agent" });

      // Release initial save and afterPaint so submission + staging settle.
      releaseInitialSave!();
      flushPaintCallbacks();
      await vi.waitFor(() => {
        expect(bridge.manifest()?.launches.some((l) => l.launchId === launchId)).toBe(true);
        expect(bridge.hasBlob(itemId)).toBe(true);
      });

      // Reload without heldBytes: original bytes survive and are ready to send.
      resetLaunchStore();
      await loadHomeLaunches();
      expect(launchStore.heldBytes.size).toBe(0);
      expect(launchStore.state.records[launchId]?.chips[0]?.itemId).toBe(itemId);
      expect(await (await readLaunchBytes(itemId))?.text()).toBe("immediate-submit-bytes");
    } finally {
      dispose();
    }
  });

  it("does not sweep or overwrite manifest when submitting while putBlob is pending before afterPaint persistSubmission", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();

    let dispose!: () => void;
    let composition!: ReturnType<typeof createHomeComposition>;
    let controller!: ReturnType<typeof createHomeLaunchController>;
    createRoot((end) => {
      dispose = end;
      composition = createHomeComposition({ mode: () => "agent" });
      controller = createHomeLaunchController({
        shell: createShellStore("connected"),
        appStore: createAppStore(),
        recents: createRecentsStore(),
        showProjects: vi.fn(),
        resumeSession: vi.fn(async () => undefined),
      });
    });

    try {
      let releasePut: (() => void) | undefined;
      bridge.setOnNextPutBlob(
        () =>
          new Promise<void>((resolve) => {
            releasePut = resolve;
          }),
      );

      const file = new File(["pending-put-submit"], "pending.txt", { type: "text/plain" });
      const added = await intakeHomeIdeaDrop([{ source: "file", file }], []);
      const itemId = added[0]!.id;
      composition.setText("Submit while put pending");
      composition.setAttachments(added);
      await vi.waitFor(() => expect(releasePut).toBeDefined());

      // Submit while putBlob is still pending AND afterPaint has NOT fired yet.
      const frozen = composition.take();
      const launchId = controller.submit({ ...frozen, mode: "agent" });

      // Complete putBlob while persistSubmission is still held in afterPaint.
      releasePut!();
      await flushMicrotasks();
      await launchStore.writeChain;

      // Transfer must NOT trigger a null composition write or sweep away the bytes.
      await outbox.sweep();
      expect(bridge.hasBlob(itemId)).toBe(true);
      expect(bridge.manifest()?.composition?.chips[0]?.itemId).toBe(itemId);

      // Now release afterPaint so persistSubmission commits the launch and consumes composition.
      flushPaintCallbacks();
      await vi.waitFor(() => {
        expect(bridge.manifest()?.launches.some((l) => l.launchId === launchId)).toBe(true);
      });
      await outbox.sweep();
      expect(bridge.hasBlob(itemId)).toBe(true);

      resetLaunchStore();
      await loadHomeLaunches();
      expect(await (await readLaunchBytes(itemId))?.text()).toBe("pending-put-submit");
    } finally {
      dispose();
    }
  });

  it("does not expose restoredComposition on refused editOnHome and succeeds restore even if post-commit sweep fails", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const itemId = "db6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7cdd";
    const refusedLaunchId = "launch-refused-restore";
    const sweepFailLaunchId = "launch-sweep-fail-restore";

    let dispose!: () => void;
    let controller!: ReturnType<typeof createHomeLaunchController>;
    let shell!: ReturnType<typeof createShellStore>;
    createRoot((end) => {
      dispose = end;
      shell = createShellStore("connected");
      controller = createHomeLaunchController({
        shell,
        appStore: createAppStore(),
        recents: createRecentsStore(),
        showProjects: vi.fn(),
        resumeSession: vi.fn(async () => undefined),
      });
    });

    try {
      await outbox.putBlob(itemId, new Blob(["restore-guard-bytes"]));
      await outbox.commit({ ...emptyManifest(), launches: [makeFailedLaunch(refusedLaunchId, itemId)] }, 0);
      await loadHomeLaunches();
      shell.openLaunch(refusedLaunchId);

      // Another window already discarded refusedLaunchId before editOnHome runs.
      bridge.commitExternal({
        format: 1,
        revision: 1,
        launches: [],
        forgotten: [refusedLaunchId],
      });

      const observedRestored: Array<string | undefined> = [];
      controller.editOnHome(refusedLaunchId);
      // Must NOT synchronously publish restoredComposition before CAS succeeds.
      observedRestored.push(controller.restoredComposition()?.text);
      await launchStore.writeChain;
      await flushMicrotasks();
      observedRestored.push(controller.restoredComposition()?.text);
      expect(observedRestored).toEqual([undefined, undefined]);

      // Now seed a valid launch and fail sweep after durable CAS commit: restore still succeeds!
      await outbox.commit(
        { ...emptyManifest(), launches: [makeFailedLaunch(sweepFailLaunchId, itemId)] },
        bridge.manifest()!.revision,
      );
      await loadHomeLaunches();
      shell.openLaunch(sweepFailLaunchId);
      bridge.setFailSweeps(true);

      controller.editOnHome(sweepFailLaunchId);
      await vi.waitFor(() => {
        expect(controller.restoredComposition()?.text).toBe("Fix workspace setup");
        expect(shell.state.launch).toBeNull();
      });
      expect(bridge.manifest()?.composition?.chips[0]?.itemId).toBe(itemId);
    } finally {
      dispose();
    }
  });

  it("scopes late-finishing attachment cleanup to its own composition revision so another window's draft and file survive", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const oldItemId = "11111111-1111-4111-8111-111111111111";
    const otherItemId = "22222222-2222-4222-8222-222222222222";

    let dispose!: () => void;
    let composition!: ReturnType<typeof createHomeComposition>;
    createRoot((end) => {
      dispose = end;
      composition = createHomeComposition({ mode: () => "agent" });
    });

    try {
      let releasePut: (() => void) | undefined;
      bridge.setOnNextPutBlob(
        () =>
          new Promise<void>((resolve) => {
            releasePut = resolve;
          }),
      );

      const oldFile = new File(["old-bytes"], "old.txt", { type: "text/plain" });
      composition.setAttachments([
        {
          id: oldItemId,
          kind: "web-file",
          name: "old.txt",
          file: oldFile,
          mime: "text/plain",
          byteLength: oldFile.size,
        },
      ]);
      await vi.waitFor(() => expect(releasePut).toBeDefined());

      // Clear Home in window 1 while putBlob for oldFile is still held.
      composition.clearAttachments();
      await flushMicrotasks();
      flushPaintCallbacks();
      await launchStore.writeChain;

      // Window 2 saves a new composition with its own file into the shared outbox.
      await outbox.putBlob(otherItemId, new Blob(["other-window-bytes"], { type: "text/plain" }));
      const currentRev = bridge.manifest()?.revision ?? 0;
      bridge.commitExternal({
        format: 1,
        revision: currentRev + 1,
        launches: [],
        composition: {
          id: "other-window-comp",
          revision: 1,
          text: "Other window text",
          mode: "agent",
          chips: [
            {
              kind: "bytes",
              itemId: otherItemId,
              name: "other.txt",
              mime: "text/plain",
              byteLength: 18,
              snapshot: "ready",
            },
          ],
          updatedAt: Date.now(),
        },
      });

      // Release the held putBlob; wait for the post-put sweep to finish.
      const sweepsBefore = bridge.sweepCalls().length;
      releasePut!();
      await vi.waitFor(() => {
        expect(bridge.sweepCalls().length).toBeGreaterThan(sweepsBefore);
        expect(bridge.hasBlob(oldItemId)).toBe(false);
      });

      // Reload: window 2's composition and file stay intact; only oldItemId is gone.
      resetLaunchStore();
      const loaded = await loadHomeLaunches();
      expect(loaded.composition?.id).toBe("other-window-comp");
      expect(loaded.composition?.text).toBe("Other window text");
      expect(bridge.hasBlob(otherItemId)).toBe(true);
      expect(await (await readLaunchBytes(otherItemId))?.text()).toBe("other-window-bytes");
      expect(bridge.hasBlob(oldItemId)).toBe(false);
    } finally {
      dispose();
    }
  });

  it("removes saved older revisions of the same composition on immediate send while keeping newer revisions and other ids", async () => {
    const bridge = installNativeHomeOutboxMock();

    let dispose!: () => void;
    let composition!: ReturnType<typeof createHomeComposition>;
    createRoot((end) => {
      dispose = end;
      composition = createHomeComposition({ mode: () => "agent" });
    });

    try {
      // Save revision 1 to storage.
      composition.setText("Older saved text");
      await flushMicrotasks();
      flushPaintCallbacks();
      await launchStore.writeChain;
      expect(bridge.manifest()?.composition?.revision).toBe(1);

      // Edit to revision 2 and submit immediately before paint saves revision 2.
      composition.setText("Edited right before send");
      await flushMicrotasks();
      const frozen = composition.take();
      expect(frozen.compositionRevision).toBe(2);

      let committed: string | undefined;
      submitHomeLaunch(
        {
          text: frozen.text,
          mode: "agent",
          chips: [],
          compositionId: frozen.compositionId,
          compositionRevision: frozen.compositionRevision,
        },
        (winner) => { committed = winner; },
      );
      flushPaintCallbacks();
      await vi.waitFor(() => expect(committed).toBeDefined());

      // Reload: older revision 1 of the sent composition was removed.
      resetLaunchStore();
      const loaded = await loadHomeLaunches();
      expect(loaded.composition).toBeUndefined();

      // Newer revision of the same id is preserved.
      const revNow = bridge.manifest()!.revision;
      bridge.commitExternal({
        format: 1,
        revision: revNow + 1,
        launches: [],
        composition: {
          id: "same-id",
          revision: 5,
          text: "Newer revision",
          chips: [],
          updatedAt: Date.now(),
        },
      });
      let committed2: string | undefined;
      submitHomeLaunch(
        {
          text: "Older send",
          mode: "agent",
          chips: [],
          compositionId: "same-id",
          compositionRevision: 3,
        },
        (winner) => { committed2 = winner; },
      );
      flushPaintCallbacks();
      await vi.waitFor(() => expect(committed2).toBeDefined());
      expect(bridge.manifest()?.composition?.text).toBe("Newer revision");

      // Different composition id is also preserved.
      const revAfter = bridge.manifest()!.revision;
      bridge.commitExternal({
        format: 1,
        revision: revAfter + 1,
        launches: [],
        composition: {
          id: "other-id",
          revision: 1,
          text: "Other composition",
          chips: [],
          updatedAt: Date.now(),
        },
      });
      let committed3: string | undefined;
      submitHomeLaunch(
        {
          text: "Another send",
          mode: "agent",
          chips: [],
          compositionId: "unrelated-id",
          compositionRevision: 2,
        },
        (winner) => { committed3 = winner; },
      );
      flushPaintCallbacks();
      await vi.waitFor(() => expect(committed3).toBeDefined());
      expect(bridge.manifest()?.composition?.id).toBe("other-id");
    } finally {
      dispose();
    }
  });

  it("refuses startAgain and editOnHome when another window advanced the launch revision, and keeps showing the remaining launch", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const itemId = "33333333-3333-4333-8333-333333333333";
    const launchId = "launch-concurrent-edit";

    let dispose!: () => void;
    let controller!: ReturnType<typeof createHomeLaunchController>;
    let shell!: ReturnType<typeof createShellStore>;
    createRoot((end) => {
      dispose = end;
      shell = createShellStore("connected");
      controller = createHomeLaunchController({
        shell,
        appStore: createAppStore(),
        recents: createRecentsStore(),
        showProjects: vi.fn(),
        resumeSession: vi.fn(async () => undefined),
      });
    });

    try {
      const base = makeFailedLaunch(launchId, itemId);
      await outbox.putBlob(itemId, new Blob(["shared-bytes"]));
      await outbox.commit({ ...emptyManifest(), launches: [base], foregroundLaunchId: launchId }, 0);
      await loadHomeLaunches();
      shell.openLaunch(launchId);

      // Another window edits the same launch (bumping localRevision from 1 to 2).
      const editedInOtherWindow: LaunchRecord = {
        ...base,
        localRevision: 2,
        text: "Edited in second window",
      };
      bridge.commitExternal({
        format: 1,
        revision: 2,
        launches: [editedInOtherWindow],
        foregroundLaunchId: launchId,
      });

      // startAgain must refuse, keep the second window's edit, and show launchId (not the removed replacement).
      controller.startAgain(launchId);
      const optimisticNext = shell.state.launch?.launchId;
      expect(optimisticNext).toBeTruthy();
      expect(optimisticNext).not.toBe(launchId);
      flushPaintCallbacks();
      await vi.waitFor(() => {
        expect(shell.state.launch?.launchId).toBe(launchId);
      });
      expect(homeLaunches.record(optimisticNext!)).toBeUndefined();
      expect(homeLaunches.record(launchId)?.text).toBe("Edited in second window");
      expect(bridge.manifest()?.launches.find((l) => l.launchId === launchId)?.text).toBe("Edited in second window");

      // Another window bumps localRevision again (2 -> 3) before editOnHome runs.
      bridge.commitExternal({
        format: 1,
        revision: 3,
        launches: [{ ...editedInOtherWindow, localRevision: 3, text: "Third window edit" }],
        foregroundLaunchId: launchId,
      });

      const restored = await restoreLaunchToComposition(launchId, {
        id: "stale-restore",
        revision: 1,
        text: "Stale window text",
        chips: [],
        updatedAt: Date.now(),
      });
      expect(restored).toBe(false);
      expect(bridge.manifest()?.composition).toBeUndefined();
      expect(bridge.manifest()?.launches.find((l) => l.launchId === launchId)?.text).toBe("Third window edit");
    } finally {
      dispose();
    }
  });

  it("reopens the old launch with its text when startAgain fails to save", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const itemId = "44444444-4444-4444-8444-444444444444";
    const launchId = "launch-failed-save-restart";

    let dispose!: () => void;
    let controller!: ReturnType<typeof createHomeLaunchController>;
    let shell!: ReturnType<typeof createShellStore>;
    createRoot((end) => {
      dispose = end;
      shell = createShellStore("connected");
      controller = createHomeLaunchController({
        shell,
        appStore: createAppStore(),
        recents: createRecentsStore(),
        showProjects: vi.fn(),
        resumeSession: vi.fn(async () => undefined),
      });
    });

    try {
      const base = makeFailedLaunch(launchId, itemId);
      await outbox.putBlob(itemId, new Blob(["kept-bytes"]));
      await outbox.commit({ ...emptyManifest(), launches: [base], foregroundLaunchId: launchId }, 0);
      await loadHomeLaunches();
      shell.openLaunch(launchId);

      // Simulate durable commit failure during startAgain.
      bridge.setFailCommits(true);
      controller.startAgain(launchId);
      const optimisticNext = shell.state.launch?.launchId;
      expect(optimisticNext).toBeTruthy();
      expect(optimisticNext).not.toBe(launchId);

      flushPaintCallbacks();
      await vi.waitFor(() => {
        expect(shell.state.launch?.launchId).toBe(launchId);
      });
      expect(homeLaunches.record(optimisticNext!)).toBeUndefined();
      expect(homeLaunches.record(launchId)?.text).toBe("Fix workspace setup");
      expect(bridge.manifest()?.launches.find((l) => l.launchId === launchId)?.text).toBe("Fix workspace setup");
    } finally {
      dispose();
    }
  });

  it("treats different content at an equal localRevision as a conflict while equal content succeeds", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();
    const itemId = "2b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c33";
    const oldLaunchId = "launch-equal-rev";

    await outbox.putBlob(itemId, new Blob(["shared-bytes"]));
    const baseLaunch = makeFailedLaunch(oldLaunchId, itemId);
    await outbox.commit({ ...emptyManifest(), launches: [baseLaunch] }, 0);
    await loadHomeLaunches();

    // Another window edits the same launch with the same localRevision (1) but different text.
    const storedBefore = await outbox.read();
    await outbox.commit(
      {
        ...storedBefore,
        launches: [{ ...baseLaunch, text: "edited in another window" }],
      },
      storedBefore.revision,
    );

    const committed: string[] = [];
    const rejected: Array<string | undefined> = [];
    replaceHomeLaunch(
      oldLaunchId,
      {
        text: "replacement text",
        mode: "agent",
        chips: baseLaunch.chips,
        compositionId: "comp-conflict",
        compositionRevision: 1,
      },
      (winner) => committed.push(winner),
      (remaining) => rejected.push(remaining),
    );
    flushPaintCallbacks();
    await launchStore.writeChain;
    await flushMicrotasks();

    expect(committed).toEqual([]);
    expect(rejected).toEqual([oldLaunchId]);
    expect(bridge.manifest()?.launches[0]?.text).toBe("edited in another window");
  });

  it("does not clear another window's composition draft with different text at the same revision", async () => {
    const bridge = installNativeHomeOutboxMock();
    const outbox = homeOutbox();

    await outbox.commit(
      {
        ...emptyManifest(),
        composition: {
          id: "comp-shared",
          revision: 2,
          text: "window 2 draft",
          mode: "agent",
          chips: [],
          updatedAt: 2000,
        },
      },
      0,
    );
    await loadHomeLaunches();

    const committed: string[] = [];
    submitHomeLaunch(
      {
        text: "window 1 submission",
        mode: "agent",
        chips: [],
        compositionId: "comp-shared",
        compositionRevision: 2,
      },
      (id) => committed.push(id),
    );
    flushPaintCallbacks();
    await launchStore.writeChain;
    await flushMicrotasks();

    expect(committed).toHaveLength(1);
    expect(bridge.manifest()?.composition?.text).toBe("window 2 draft");
  });

  it("preserves a newer waiting draft save when a late-finishing removed-attachment cleanup runs", async () => {
    let markPutBlobEntered!: () => void;
    const putBlobEntered = new Promise<void>((resolve) => {
      markPutBlobEntered = resolve;
    });
    let releasePutBlob!: () => void;
    const putBlobBlocked = new Promise<void>((resolve) => {
      releasePutBlob = resolve;
    });
    let holdNextRead = false;
    let markReadHeld!: () => void;
    const readHeld = new Promise<void>((resolve) => {
      markReadHeld = resolve;
    });
    let releaseRead!: () => void;
    const readBlocked = new Promise<void>((resolve) => {
      releaseRead = resolve;
    });
    const outbox = homeOutbox();
    const realPutBlob = outbox.putBlob.bind(outbox);
    const putSpy = vi.spyOn(outbox, "putBlob").mockImplementation(async (itemId, bytes) => {
      markPutBlobEntered();
      await putBlobBlocked;
      await realPutBlob(itemId, bytes);
    });
    const realRead = outbox.read.bind(outbox);
    const readSpy = vi.spyOn(outbox, "read").mockImplementation(async () => {
      if (holdNextRead) {
        holdNextRead = false;
        markReadHeld();
        await readBlocked;
      }
      return realRead();
    });

    let comp!: ReturnType<typeof createHomeComposition>;
    let dispose!: () => void;
    createRoot((end) => {
      dispose = end;
      comp = createHomeComposition({ mode: () => "agent" });
    });

    try {
      // 1. Save text and file; wait until putBlob is actually entered before removing.
      comp.setText("initial text");
      comp.setAttachments([
        {
          id: "item-late",
          kind: "web-file",
          name: "notes.txt",
          file: new File(["hello"], "notes.txt", { type: "text/plain" }),
          mime: "text/plain",
          byteLength: 5,
        },
      ]);
      flush();
      await putBlobEntered;

      // 2. Remove the file and hold the next manifest read while the newer draft waits.
      holdNextRead = true;
      comp.setAttachments([]);
      comp.setText("newer text after remove");
      flush();
      flushPaintCallbacks();

      // 3. Release putBlob first, wait for the held manifest read, then release the read.
      releasePutBlob();
      await readHeld;
      releaseRead();

      await vi.waitFor(async () => {
        const stored = await realRead();
        expect(stored.composition?.text).toBe("newer text after remove");
      });

      // 4. Reload / restore verifies the new text survived.
      const storedAfter = await realRead();
      expect(storedAfter.composition?.text).toBe("newer text after remove");
      expect(storedAfter.composition?.chips).toEqual([]);
    } finally {
      readSpy.mockRestore();
      putSpy.mockRestore();
      dispose();
    }
  });
});
