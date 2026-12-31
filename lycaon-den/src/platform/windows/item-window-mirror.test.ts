import { afterEach, describe, expect, it, vi } from "vitest";
import {
  abandonFileTabTransfer,
  beginFileTabTransfer,
  commitFileTabTransfer,
  itemWindowInventoryReady,
  itemWindowViews,
  listenFileTabTransfer,
  readyFileTabTransfer,
  returnFileTabTransfer,
  startItemWindowViewMirror,
  type FileTabTransferSettled,
  type ItemWindowView,
} from "./item-windows.ts";

const host = vi.hoisted(() => ({
  invoke: vi.fn<(...args: unknown[]) => Promise<unknown>>(),
  listen: vi.fn<(event: string, handler: (event: { payload: ItemWindowView[] }) => void) => Promise<() => void>>(),
}));
vi.mock("@tauri-apps/api/core", () => ({ invoke: host.invoke }));
vi.mock("../runtime.ts", () => ({ isTauriRuntime: () => true }));
vi.mock("./window-channel.ts", () => ({ listenHostEvent: host.listen }));
let stop: (() => void) | undefined;
afterEach(() => { stop?.(); stop = undefined; vi.resetAllMocks(); });

describe("window registry mirror", () => {
  it("keeps a live registry update that arrives before the initial list response", async () => {
    const latest: ItemWindowView[] = [{ label: "file:7", title: "notes.txt", viewNumber: 7, kind: "file", projectId: "p" }];
    host.listen.mockImplementation(async (_event, handler) => { handler({ payload: latest }); return () => undefined; });
    host.invoke.mockResolvedValue([]);
    stop = await startItemWindowViewMirror();
    expect(itemWindowViews()).toEqual(latest);
  });

  it("shares one subscription until its last subscriber leaves and never replays a stale list", async () => {
    let deliver: (event: { payload: ItemWindowView[] }) => void = () => {};
    const unlisten = vi.fn();
    host.listen.mockImplementation(async (_event, handler) => { deliver = handler; return unlisten; });
    let resolveList: (value: ItemWindowView[]) => void = () => {};
    host.invoke.mockImplementation(() => new Promise(resolve => { resolveList = resolve; }));
    const first = startItemWindowViewMirror();
    const second = startItemWindowViewMirror();
    await vi.waitFor(() => expect(host.invoke).toHaveBeenCalledOnce());
    deliver({ payload: [] });
    resolveList([{ label: "file:2", title: "closed.txt", viewNumber: 2, kind: "file", projectId: "p" }]);
    const stopFirst = await first;
    stop = await second;
    expect(itemWindowViews()).toEqual([]);
    stopFirst(); stopFirst();
    expect(unlisten).not.toHaveBeenCalled();
    const latest: ItemWindowView[] = [{ label: "file:9", title: "new.txt", viewNumber: 9, kind: "file", projectId: "p" }];
    deliver({ payload: latest });
    expect(itemWindowViews()).toEqual(latest);
    expect(host.listen).toHaveBeenCalledOnce();
    expect(host.invoke).toHaveBeenCalledOnce();
    stop(); stop = undefined;
    expect(unlisten).toHaveBeenCalledOnce();
    deliver({ payload: [] });
    expect(itemWindowViews()).toEqual(latest);
  });

  it("can retry subscription setup after a native listener failure", async () => {
    host.listen.mockRejectedValueOnce(new Error("Host unavailable"));
    await expect(startItemWindowViewMirror()).rejects.toThrow("Host unavailable");
    const unlisten = vi.fn();
    host.listen.mockResolvedValue(unlisten);
    host.invoke.mockResolvedValue([]);
    stop = await startItemWindowViewMirror();
    expect(host.listen).toHaveBeenCalledTimes(2);
    stop(); stop = undefined;
    expect(unlisten).toHaveBeenCalledOnce();
  });

  it("retains the live subscription when an event arrives before initial list rejection", async () => {
    let deliver: (event: { payload: ItemWindowView[] }) => void = () => {};
    const unlisten = vi.fn();
    host.listen.mockImplementationOnce(async (_event, handler) => {
      deliver = handler;
      return unlisten;
    });
    let rejectList: (err: Error) => void = () => {};
    host.invoke.mockImplementationOnce(() => new Promise((_res, rej) => { rejectList = rej; }));

    const first = startItemWindowViewMirror();
    const second = startItemWindowViewMirror();
    await vi.waitFor(() => expect(host.invoke).toHaveBeenCalledOnce());

    const live: ItemWindowView[] = [{ label: "file:1", title: "live.ts", viewNumber: 1, kind: "file", projectId: "p" }];
    deliver({ payload: live });
    rejectList(new Error("initial list failed"));

    const stopFirst = await first;
    const stopSecond = await second;
    expect(itemWindowInventoryReady()).toBe(true);
    expect(itemWindowViews()).toEqual(live);
    expect(unlisten).not.toHaveBeenCalled();

    const later: ItemWindowView[] = [{ label: "file:2", title: "later.ts", viewNumber: 2, kind: "file", projectId: "p" }];
    deliver({ payload: later });
    expect(itemWindowViews()).toEqual(later);
    expect(host.listen).toHaveBeenCalledOnce();

    stopFirst();
    expect(unlisten).not.toHaveBeenCalled();
    expect(itemWindowInventoryReady()).toBe(true);

    stopSecond();
    expect(unlisten).toHaveBeenCalledOnce();
    expect(itemWindowInventoryReady()).toBe(false);

    // Late callbacks after final release are ignored.
    deliver({ payload: [{ label: "file:3", title: "stale.ts", viewNumber: 3, kind: "file", projectId: "p" }] });
    expect(itemWindowViews()).toEqual(later);
    expect(itemWindowInventoryReady()).toBe(false);
  });

  it("cleans up, rejects, and recovers cleanly when initial list fails with no live event", async () => {
    const unlisten1 = vi.fn();
    host.listen.mockResolvedValueOnce(unlisten1);
    host.invoke.mockRejectedValueOnce(new Error("list failed"));

    await expect(startItemWindowViewMirror()).rejects.toThrow("list failed");
    expect(unlisten1).toHaveBeenCalledOnce();
    expect(itemWindowInventoryReady()).toBe(false);

    let deliver2: (event: { payload: ItemWindowView[] }) => void = () => {};
    const unlisten2 = vi.fn();
    host.listen.mockImplementationOnce(async (_event, handler) => {
      deliver2 = handler;
      return unlisten2;
    });
    const initial: ItemWindowView[] = [{ label: "file:4", title: "recovered.ts", viewNumber: 4, kind: "file", projectId: "p" }];
    host.invoke.mockResolvedValueOnce(initial);

    stop = await startItemWindowViewMirror();
    expect(itemWindowInventoryReady()).toBe(true);
    expect(itemWindowViews()).toEqual(initial);

    const next: ItemWindowView[] = [{ label: "file:5", title: "next.ts", viewNumber: 5, kind: "file", projectId: "p" }];
    deliver2({ payload: next });
    expect(itemWindowViews()).toEqual(next);
    expect(host.listen).toHaveBeenCalledTimes(2);
  });

  it("releases the subscription when disposed while listener registration is still pending", async () => {
    let resolveListen: (unlisten: () => void) => void = () => {};
    let deliver: (event: { payload: ItemWindowView[] }) => void = () => {};
    const unlisten = vi.fn();
    host.listen.mockImplementationOnce((_event, handler) => new Promise((resolve) => {
      deliver = handler;
      resolveListen = resolve;
    }));
    host.invoke.mockResolvedValueOnce([{ label: "file:6", title: "late.ts", viewNumber: 6, kind: "file", projectId: "p" }]);

    // Public disposal pattern used by shell-navigation-sinks when unmounted before startup resolves.
    let disposed = false;
    let activeStop: (() => void) | undefined;
    const startup = startItemWindowViewMirror().then((release) => {
      if (disposed) release();
      else activeStop = release;
    });

    disposed = true;
    resolveListen(unlisten);
    await startup;

    expect(activeStop).toBeUndefined();
    expect(unlisten).toHaveBeenCalledOnce();
    expect(itemWindowInventoryReady()).toBe(false);

    // Late callback after release does not mark inventory ready.
    deliver({ payload: [{ label: "file:7", title: "ghost.ts", viewNumber: 7, kind: "file", projectId: "p" }] });
    expect(itemWindowInventoryReady()).toBe(false);
  });

  it("forwards native file tab transfer lifecycle commands and settlement events", async () => {
    host.invoke.mockResolvedValueOnce("transfer-token");
    await expect(
      beginFileTabTransfer({ projectId: "p", rootId: "root", path: "a.ts", title: "a.ts" }),
    ).resolves.toBe("transfer-token");
    expect(host.invoke).toHaveBeenCalledWith("begin_native_file_tab_drag", {
      projectId: "p",
      rootId: "root",
      path: "a.ts",
      fileId: null,
      worktreeId: null,
      branchId: null,
      title: "a.ts",
    });

    await readyFileTabTransfer("transfer-token");
    expect(host.invoke).toHaveBeenCalledWith("ready_file_tab_transfer", { token: "transfer-token" });

    await abandonFileTabTransfer("transfer-token");
    expect(host.invoke).toHaveBeenCalledWith("abandon_file_tab_transfer", { token: "transfer-token" });

    await commitFileTabTransfer("transfer-token");
    expect(host.invoke).toHaveBeenCalledWith("commit_file_tab_transfer", { token: "transfer-token" });

    await returnFileTabTransfer("transfer-token");
    expect(host.invoke).toHaveBeenCalledWith("return_file_tab_transfer", { token: "transfer-token" });

    const settled: FileTabTransferSettled[] = [];
    const unlisten = vi.fn();
    host.listen.mockImplementationOnce(async (event, handler) => {
      expect(event).toBe("file-tab-transfer");
      (handler as unknown as (e: { payload: FileTabTransferSettled }) => void)({
        payload: { token: "transfer-token", outcome: "committed" },
      });
      return unlisten;
    });
    const stopTransfer = await listenFileTabTransfer((event) => settled.push(event));
    expect(settled).toEqual([{ token: "transfer-token", outcome: "committed" }]);
    stopTransfer();
  });
});
