import { createRoot } from "solid-js";
import { IDBFactory } from "fake-indexeddb";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createHomeComposition } from "../home-composition.ts";
import { emptyManifest, type HomeOutboxManifest, type LaunchRecord } from "./home-launch-model.ts";
import { homeOutbox } from "./home-outbox.ts";
import { launchStore } from "./home-launch-state.ts";
import {
  forgetLaunch,
  loadHomeLaunches,
  readLaunchBytes,
  replaceHomeLaunch,
  restoreLaunchToComposition,
} from "./home-launches.ts";

const host = vi.hoisted(() => ({
  invoke: vi.fn(),
  native: vi.fn(),
  paintCallbacks: [] as Array<() => void>,
  holdPaint: true,
}));

vi.mock("@tauri-apps/api/core", () => ({ invoke: host.invoke }));
vi.mock("../../platform/runtime.ts", () => ({ isTauriRuntime: host.native }));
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
  const sweepCalls: Array<{ reachableIds: string[]; expectedRevision: number; removed: number }> = [];

  host.native.mockReturnValue(true);
  host.invoke.mockImplementation(async (cmd: string, args?: unknown, reqOptions?: { headers?: Record<string, string> }) => {
    switch (cmd) {
      case "read_home_outbox":
        return manifest ? structuredClone(manifest) : null;
      case "commit_home_outbox": {
        if (failNextCommit) {
          throw new Error("outbox commit rejected");
        }
        const { manifest: next, expectedRevision } = args as { manifest: HomeOutboxManifest; expectedRevision: number };
        const currentRev = manifest?.revision ?? 0;
        if (currentRev !== expectedRevision) {
          return { committed: false, manifest: manifest ? structuredClone(manifest) : null };
        }
        manifest = { ...structuredClone(next), format: 1, revision: expectedRevision + 1 };
        return { committed: true, manifest: structuredClone(manifest) };
      }
      case "put_home_outbox_blob": {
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
    setFailCommits: (fail: boolean) => { failNextCommit = fail; },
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
    const replacementId = replaceHomeLaunch(
      oldLaunchId,
      {
        text: oldRecord.text,
        mode: oldRecord.mode,
        chips: oldRecord.chips,
        compositionId: "comp-browser-replacement",
        compositionRevision: 1,
      },
      (winner) => committedIds.push(winner),
    );

    // Sweep while replacement is still held in afterPaint: old launch keeps itemId reachable.
    await outbox.sweep();
    expect(await (await outbox.readBlob(itemId))?.text()).toBe("browser-sole-bytes");
    expect(committedIds).toEqual([]);

    // Release afterPaint: atomic CAS commits replacement, then sweep keeps itemId reachable.
    flushPaintCallbacks();
    await launchStore.writeChain;
    await new Promise((resolve) => setTimeout(resolve, 25));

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
      await flushMicrotasks();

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
});
