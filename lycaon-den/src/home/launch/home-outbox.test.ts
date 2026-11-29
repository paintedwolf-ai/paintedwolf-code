import { beforeEach, expect, it, vi } from "vitest";
import { emptyManifest, type HomeOutboxManifest } from "./home-launch-model.ts";
import { homeOutbox } from "./home-outbox.ts";

const host = vi.hoisted(() => ({ invoke: vi.fn() }));
vi.mock("@tauri-apps/api/core", () => ({ invoke: host.invoke }));
vi.mock("../../platform/runtime.ts", () => ({ isTauriRuntime: () => true }));

beforeEach(() => host.invoke.mockReset());

it("keeps unknown manifest formats and respects a newer saved revision", async () => {
  const outbox = homeOutbox();
  host.invoke.mockResolvedValueOnce(null);
  await expect(outbox.read()).resolves.toEqual(emptyManifest());
  host.invoke.mockResolvedValueOnce({ format: 2, revision: 6, launches: [] });
  await expect(outbox.read()).rejects.toThrow("unknown format");

  const current = { ...emptyManifest(), revision: 6 };
  host.invoke.mockResolvedValueOnce({ committed: false, manifest: current });
  await expect(outbox.commit(emptyManifest(), 5)).resolves.toEqual({ committed: false, manifest: current });
  expect(host.invoke).toHaveBeenLastCalledWith("commit_home_outbox", {
    manifest: emptyManifest(), expectedRevision: 5,
  });
});

it("passes only reachable attachment copies and the observed manifest revision to native sweep", async () => {
  const outbox = homeOutbox();
  const manifest: HomeOutboxManifest = {
    format: 1, revision: 6, launches: [],
    composition: {
      id: "idea", revision: 1, text: "Read the notes", updatedAt: 0,
      chips: [
        { kind: "bytes", itemId: "copy", name: "notes.txt", byteLength: 4, mime: "text/plain", snapshot: "ready" },
        { kind: "reject", itemId: "rejected", name: "unknown", reason: "Missing" },
      ],
    },
  };
  host.invoke.mockResolvedValueOnce(manifest);
  await outbox.sweep();
  expect(host.invoke).toHaveBeenNthCalledWith(1, "read_home_outbox");
  expect(host.invoke).toHaveBeenNthCalledWith(2, "sweep_home_outbox", { reachableIds: ["copy"], expectedRevision: 6 });
});

it("keeps transport errors distinct from a missing attachment or fingerprint", async () => {
  const outbox = homeOutbox();
  const copy = new Uint8Array([1, 2, 3]);
  await outbox.putBlob("copy", new Blob([copy]));
  expect(host.invoke).toHaveBeenLastCalledWith("put_home_outbox_blob", copy, { headers: { "x-home-item": "copy" } });

  host.invoke.mockRejectedValueOnce("missing");
  await expect(outbox.readBlob("gone")).resolves.toBeUndefined();
  host.invoke.mockRejectedValueOnce(new Error("Cannot reach storage"));
  await expect(outbox.readBlob("copy")).rejects.toThrow("Cannot reach storage");
  host.invoke.mockResolvedValueOnce(copy.buffer);
  expect((await outbox.readBlob("copy"))?.size).toBe(3);

  host.invoke.mockResolvedValueOnce(null);
  await expect(outbox.fingerprint("/workspace/notes.txt")).resolves.toBeUndefined();
  expect(host.invoke).toHaveBeenLastCalledWith("fingerprint_home_path", { path: "/workspace/notes.txt" });
});
