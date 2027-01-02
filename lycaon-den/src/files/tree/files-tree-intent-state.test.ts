// @vitest-environment jsdom
import { beforeEach, expect, it, vi } from "vitest";
import { clientIdentity } from "../../platform/connection/client-identity.ts";
import { loadSharedAppState, resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import {
  mergePeerTreeIntents,
  parseFilesTreeIntentState,
  restoredFilesTreeDisclosures,
  restoredWorkerTreeDisclosures,
  saveFilesTreeIntent,
  saveWorkerTreeDisclosures,
} from "./files-tree-intent-state.ts";


beforeEach(() => {
  localStorage.clear();
  resetAppStateSnapshotForTests();
  vi.restoreAllMocks();
});

const expanded = () => [
  { address: { root_id: "root", path: "." }, open: true, recursive: true },
  { address: { root_id: "root", path: "generated" }, open: false, recursive: true },
];

it("restores recursive expansion and collapsed exceptions from a saved immutable configuration", async () => {
  const intent = expanded();
  await saveFilesTreeIntent("workspace", "revision", intent);
  intent[0]!.open = false;
  resetAppStateSnapshotForTests();
  await loadSharedAppState();
  expect(restoredFilesTreeDisclosures("workspace")).toEqual(expanded());
  const copy = restoredFilesTreeDisclosures("workspace")!;
  copy[0]!.open = false;
  expect(restoredFilesTreeDisclosures("workspace")).toEqual(expanded());
});

it("serializes simultaneous workspace saves without losing either configuration", async () => {
  await Promise.all([
    saveFilesTreeIntent("first", "one", expanded()),
    saveFilesTreeIntent("second", "two", []),
  ]);
  resetAppStateSnapshotForTests();
  await loadSharedAppState();
  expect(restoredFilesTreeDisclosures("first")).toEqual(expanded());
  expect(restoredFilesTreeDisclosures("second")).toEqual([]);
});

it("retries a failed save even when its revision is already in the local snapshot", async () => {
  vi.spyOn(localStorage, "setItem").mockImplementationOnce(() => { throw new DOMException("Disk unavailable", "QuotaExceededError"); });
  await expect(saveFilesTreeIntent("workspace", "one", expanded())).rejects.toThrow("Disk unavailable");
  await saveFilesTreeIntent("workspace", "one", expanded());
  resetAppStateSnapshotForTests();
  await loadSharedAppState();
  expect(restoredFilesTreeDisclosures("workspace")).toEqual(expanded());
});

it("refuses an invalid configuration as a whole instead of changing its meaning", () => {
  const record = (disclosures: unknown) => ({ byWindow: { [clientIdentity()]: { byWorkspace: {
    workspace: { revision: "one", touchedAt: 1, disclosures },
  } } } });
  expect(parseFilesTreeIntentState(record(expanded()))).toBeDefined();
  expect(parseFilesTreeIntentState(record([...expanded(), { address: { root_id: "root", path: "../escape" }, open: true, recursive: true }]))).toBeUndefined();
  expect(parseFilesTreeIntentState(record(Array.from({ length: 2049 }, () => expanded()[0])))).toBeUndefined();
});


it("keeps this window's pending configuration when a peer publishes an older copy", () => {
  const local = { byWorkspace: { workspace: { revision: "new", disclosures: expanded(), touchedAt: 2 } }, touchedAt: 2 };
  const peer = { byWorkspace: { workspace: { revision: "peer", disclosures: [], touchedAt: 3 } }, touchedAt: 3 };
  const incoming = { byWindow: { main: { ...local, byWorkspace: { workspace: { ...local.byWorkspace.workspace, revision: "old" } } }, peer } };
  const merged = mergePeerTreeIntents({ byWindow: { main: local } }, incoming, "main");
  expect(merged?.byWindow.main).toBe(local);
  expect(merged?.byWindow.peer).toEqual(peer);
});

it("persists, restores, filters, and clears per-chat worker tree disclosures safely", () => {
  expect(restoredWorkerTreeDisclosures("", "chat-1")).toEqual([]);
  expect(restoredWorkerTreeDisclosures("ws", undefined)).toEqual([]);
  expect(restoredWorkerTreeDisclosures("ws", "chat-1")).toEqual([]);

  const valid = [
    { address: { workspace_key: "wk-1", root_id: "wk-1", path: "." }, open: true, recursive: false },
    { address: { root_id: "loc-scratch", path: "." }, open: true, recursive: false },
  ];
  saveWorkerTreeDisclosures("ws", "chat-1", valid);
  expect(restoredWorkerTreeDisclosures("ws", "chat-1")).toEqual(valid);

  // Filters malformed entries and handles corrupt JSON without throwing.
  localStorage.setItem(
    "den:files-tree-worker-disclosures:ws:chat-1",
    JSON.stringify([...valid, { address: { workspace_key: "", root_id: "r1", path: "." }, open: true, recursive: false }, null]),
  );
  expect(restoredWorkerTreeDisclosures("ws", "chat-1")).toEqual(valid);

  localStorage.setItem("den:files-tree-worker-disclosures:ws:chat-1", "{bad json");
  expect(restoredWorkerTreeDisclosures("ws", "chat-1")).toEqual([]);

  // Saving empty disclosures removes the key; storage errors are swallowed.
  saveWorkerTreeDisclosures("ws", "chat-1", []);
  expect(localStorage.getItem("den:files-tree-worker-disclosures:ws:chat-1")).toBeNull();
  vi.spyOn(localStorage, "setItem").mockImplementationOnce(() => {
    throw new DOMException("Quota exceeded", "QuotaExceededError");
  });
  expect(() => saveWorkerTreeDisclosures("ws", "chat-1", valid)).not.toThrow();
});
