// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createRoot, createSignal, flush } from "solid-js";
import type { FileTabTransferSettled, FileTabWindowDrag } from "../../platform/windows/item-windows.ts";
import { createShellPeerWindows } from "../../components/shell/shell-peer-windows.ts";
import { createFilesTabTransfers } from "./files-tab-transfer.ts";
import { createFilesTabDrag } from "./files-tab-drag.ts";
import { applyFilesBufferDraft, applyFilesBufferLoad } from "../documents/project-files-buffer-io.ts";
import { filesBufferText, projectFilesState, suspendFilesBufferContent } from "../documents/files-buffer-state.ts";
import { closeFilesBuffer, openFilesBuffer, resetProjectFilesForTests, type FilesBufferRelease } from "../documents/project-files-buffer-lifecycle.ts";
import { scheduleFilesDraftSync } from "../documents/files-draft-sync.ts";
import { publishProjectFolders } from "../source/project-checkout-test-fixture.ts";
import { required } from "../../test/at.ts";

const shell = vi.hoisted(() => {
  let listener: ((event: FileTabTransferSettled) => void) | undefined;
  return {
    beginTransfer: vi.fn(async () => "transfer-token"),
    ready: vi.fn(async (_token: string) => {}),
    abandon: vi.fn(async (_token: string) => {}),
    listen: vi.fn(async (handler: (event: FileTabTransferSettled) => void) => {
      listener = handler;
      return () => { listener = undefined; };
    }),
    settle(event: FileTabTransferSettled) {
      if (!listener) throw new Error("No transfer observer");
      listener(event);
    },
  };
});
const effects = vi.hoisted(() => ({
  publish: vi.fn(async () => true),
  persist: vi.fn(),
}));
vi.mock("../../platform/windows/item-windows.ts", async (original) => ({
  ...await original<typeof import("../../platform/windows/item-windows.ts")>(),
  beginFileTabTransfer: shell.beginTransfer,
  readyFileTabTransfer: shell.ready,
  abandonFileTabTransfer: shell.abandon,
  listenFileTabTransfer: shell.listen,
}));
vi.mock("../documents/editor-document.ts", async (original) => ({
  ...await original<typeof import("../documents/editor-document.ts")>(),
  publishEditorDocumentDraft: effects.publish,
}));
vi.mock("../editor/editor-session-fidelity.ts", async (original) => ({
  ...await original<typeof import("../editor/editor-session-fidelity.ts")>(),
  scheduleSessionFidelityPersist: effects.persist,
}));
vi.mock("../../chat/composer/chat-attachment-drag.ts", () => ({
  cancelPointerChatAttachmentDrag: vi.fn(),
  finishPointerChatAttachmentDrag: () => false,
  updatePointerChatAttachmentDrag: () => false,
}));

function deferred<T>() {
  let resolve: ((value: T) => void) | undefined;
  const promise = new Promise<T>((accept) => { resolve = accept; });
  return { promise, resolve(value: T) { required(resolve)(value); } };
}

const PROJECT = "handoff-project";
function fixture() {
  const key = openFilesBuffer(PROJECT, { rootId: "root", rootLabel: "Root", path: "draft.txt", intent: "permanent" });
  applyFilesBufferLoad(PROJECT, key, {
    file_id: "", version_id: "", workspace_id: "workspace", workspace_kind: "project",
    path: "draft.txt", content: "base", over_limit: false, writable: true,
    binary: false, size_bytes: 4, sha256: "base-sha",
  });
  scheduleFilesDraftSync(PROJECT, key, () => applyFilesBufferDraft(PROJECT, key, "latest draft"));
  const close = vi.fn(async (): Promise<FilesBufferRelease> => "released");
  const moved = vi.fn();
  const transfers = createFilesTabTransfers({ projectId: () => PROJECT, closeBuffer: close, onFileTabMovedOut: () => moved });
  return { key, close, moved, transfers };
}

beforeEach(() => {
  vi.clearAllMocks();
  resetProjectFilesForTests();
  publishProjectFolders(PROJECT, "root");
  effects.publish.mockResolvedValue(true);
});
afterEach(() => {
  window.dispatchEvent(new PointerEvent("pointercancel"));
  document.body.replaceChildren();
  resetProjectFilesForTests();
});

describe("compositor tab handoff", () => {
  it("publishes the debounced draft before ready and releases only after the shell commits", async () => {
    const f = fixture();
    const publication = deferred<boolean>();
    effects.publish.mockImplementationOnce(async () => {
      expect(filesBufferText(required(projectFilesState(PROJECT).byKey[f.key]))).toBe("latest draft");
      return publication.promise;
    });
    const stop = await f.transfers.observe();
    f.transfers.start(async () => "token", f.key);
    await vi.waitFor(() => expect(effects.publish).toHaveBeenCalledOnce());
    expect(shell.ready).not.toHaveBeenCalled();
    expect(f.close).not.toHaveBeenCalled();
    publication.resolve(true);
    await vi.waitFor(() => expect(shell.ready).toHaveBeenCalledWith("token"));
    expect(f.close).not.toHaveBeenCalled();
    shell.settle({ token: "token", outcome: "committed" });
    await vi.waitFor(() => expect(f.moved).toHaveBeenCalledWith(f.key));
    expect(f.close).toHaveBeenCalledWith(f.key);
    expect(effects.persist).toHaveBeenCalledOnce();
    stop();
  });

  it("abandons rejected publication without releasing the source", async () => {
    const f = fixture();
    effects.publish.mockResolvedValueOnce(false);
    f.transfers.start(async () => "token", f.key);
    await vi.waitFor(() => expect(shell.abandon).toHaveBeenCalledWith("token"));
    expect(shell.ready).not.toHaveBeenCalled();
    expect(f.close).not.toHaveBeenCalled();
  });

  it("retains a canceled source and a source restored by close recovery", async () => {
    const f = fixture();
    const stop = await f.transfers.observe();
    f.transfers.start(async () => "canceled", f.key);
    await vi.waitFor(() => expect(shell.ready).toHaveBeenCalledWith("canceled"));
    shell.settle({ token: "canceled", outcome: "cancelled" });
    expect(f.close).not.toHaveBeenCalled();
    f.close.mockResolvedValueOnce("restored");
    await f.transfers.releaseCommittedSource(f.key);
    expect(effects.persist).not.toHaveBeenCalled();
    expect(f.moved).not.toHaveBeenCalled();
    stop();
  });
});

function coordinateDrag(f: ReturnType<typeof fixture>, controller: FileTabWindowDrag) {
  const strip = document.createElement("div");
  strip.getBoundingClientRect = () => new DOMRect(0, 0, 200, 30);
  const tab = document.createElement("div");
  Object.assign(tab, { setPointerCapture() {}, hasPointerCapture: () => false, releasePointerCapture() {} });
  strip.append(tab);
  document.body.append(strip);
  const drag = createFilesTabDrag({
    projectId: () => PROJECT, state: () => projectFilesState(PROJECT), filesRoots: () => [],
    tabsElement: () => strip, scrollerElement: () => strip, closeBuffer: f.close,
    fileTabWindowDrag: () => controller, openInNewWindow: () => undefined, onFileTabMovedOut: () => f.moved,
  });
  tab.addEventListener("pointerdown", (event) => drag.onTabPointerDown(f.key, event));
  tab.dispatchEvent(new PointerEvent("pointerdown", { button: 0, pointerId: 1, clientX: 10, clientY: 10 }));
  window.dispatchEvent(new PointerEvent("pointermove", { pointerId: 1, clientX: 10, clientY: 100, screenX: 20, screenY: 200 }));
  return () => window.dispatchEvent(new PointerEvent("pointerup", { pointerId: 1, clientX: 10, clientY: 100, screenX: 20, screenY: 200 }));
}

describe("coordinate tab handoff", () => {
  it.each(["window", "coordinate", "compositor"])("retains the draft if release rejects after a %s handoff", async mode => {
    const f = fixture();
    const failure = new Error("release failed");
    const debug = vi.spyOn(console, "debug");
    const controller = {
      begin: vi.fn(async () => "window"), move: vi.fn(async () => true),
      finish: vi.fn(async () => true), cancel: vi.fn(async () => true),
    };
    f.close.mockRejectedValueOnce(failure);
    const stop = await f.transfers.observe();
    try {
      if (mode === "compositor") {
        f.transfers.start(async () => "transfer", f.key);
        await vi.waitFor(() => expect(shell.ready).toHaveBeenCalledWith("transfer"));
        shell.settle({ token: "transfer", outcome: "committed" });
      } else if (mode === "coordinate") {
        coordinateDrag(f, controller)();
      } else {
        const open = vi.fn(async () => undefined);
        const drag = createFilesTabDrag({
          projectId: () => PROJECT, state: () => projectFilesState(PROJECT), filesRoots: () => [],
          tabsElement: () => undefined, scrollerElement: () => undefined, closeBuffer: f.close,
          fileTabWindowDrag: () => undefined, openInNewWindow: () => open, onFileTabMovedOut: () => f.moved,
        });
        drag.pullOffWithoutNativeDrag(f.key);
        await vi.waitFor(() => expect(open).toHaveBeenCalledOnce());
        expect(effects.publish).toHaveBeenCalledBefore(open);
      }
      await vi.waitFor(() => expect(debug.mock.calls.some(args => args.includes(failure))).toBe(true));
      expect(f.close).toHaveBeenCalledExactlyOnceWith(f.key);
      expect(effects.publish).toHaveBeenCalledBefore(f.close);
      if (mode === "coordinate") {
        expect(controller.finish).toHaveBeenCalledBefore(f.close);
        expect(controller.cancel).not.toHaveBeenCalled();
      }
      const source = required(projectFilesState(PROJECT).byKey[f.key]);
      expect(source.dirty).toBe(true);
      expect(filesBufferText(source)).toBe("latest draft");
      expect(effects.persist).not.toHaveBeenCalled();
      expect(f.moved).not.toHaveBeenCalled();
    } finally {
      debug.mockRestore();
      stop();
    }
  });

  it("waits for publication and outstanding movement before committing and releasing", async () => {
    const f = fixture();
    const publication = deferred<boolean>();
    const movement = deferred<boolean>();
    const controller = { begin: vi.fn(async () => "window"), move: vi.fn(() => movement.promise), finish: vi.fn(async () => true), cancel: vi.fn(async () => true) };
    effects.publish.mockImplementationOnce(async () => {
      expect(filesBufferText(required(projectFilesState(PROJECT).byKey[f.key]))).toBe("latest draft");
      return publication.promise;
    });
    const finish = coordinateDrag(f, controller);
    await vi.waitFor(() => expect(controller.move).toHaveBeenCalledOnce());
    finish();
    await vi.waitFor(() => expect(effects.publish).toHaveBeenCalledOnce());
    expect(controller.finish).not.toHaveBeenCalled();
    publication.resolve(true);
    await Promise.resolve();
    expect(controller.finish).not.toHaveBeenCalled();
    movement.resolve(true);
    await vi.waitFor(() => expect(f.moved).toHaveBeenCalledWith(f.key));
    expect(controller.finish).toHaveBeenCalledWith("window", { x: 20, y: 200 });
    expect(controller.cancel).not.toHaveBeenCalled();
    expect(effects.persist).toHaveBeenCalledOnce();
  });

  it.each(["publication", "commit"])("cancels failed %s without releasing the source", async (failure) => {
    const f = fixture();
    effects.publish.mockResolvedValueOnce(failure !== "publication");
    const controller = { begin: vi.fn(async () => "window"), move: vi.fn(async () => true), finish: vi.fn(async () => failure !== "commit"), cancel: vi.fn(async () => true) };
    const finish = coordinateDrag(f, controller);
    finish();
    await vi.waitFor(() => expect(controller.cancel).toHaveBeenCalledWith("window"));
    expect(f.close).not.toHaveBeenCalled();
    expect(effects.persist).not.toHaveBeenCalled();
    if (failure === "publication") expect(controller.finish).not.toHaveBeenCalled();
  });

  it("transfers an open file tab through shell peer windows and rejects missing context", async () => {
    const f = fixture();
    let currentProjectId: string | null = null;
    const peerWindows = createRoot((dispose) => {
      const created = createShellPeerWindows({
        shell: { state: { activeProjectId: null }, beginStageSwitch: vi.fn() } as never,
        appStore: { state: { currentSession: null, sidecarStatus: "disconnected" } } as never,
        projects: { byId: () => undefined } as never,
        activeProjectId: () => currentProjectId,
        activeProject: () => undefined,
        stageAvailable: () => false,
        itemSubject: null,
        stageColumnStageId: () => null,
        placeableStageId: () => null,
        splitLive: () => false,
        projectSessions: { state: { rows: [] } } as never,
        activeChat: () => null,
        openStage: vi.fn(),
      });
      dispose();
      return created;
    });
    await expect(peerWindows.transferFileTab(f.key)).rejects.toThrow("No project is bound to the file tab.");
    currentProjectId = PROJECT;
    await expect(peerWindows.transferFileTab("missing-key")).rejects.toThrow("The file tab is no longer open.");
    await expect(peerWindows.transferFileTab(f.key)).resolves.toBe("transfer-token");
    expect(shell.beginTransfer).toHaveBeenCalledWith({
      projectId: PROJECT,
      rootId: "root",
      branchId: "",
      path: "draft.txt",
      title: "draft.txt",
    });
  });

  it("keeps tab moves working after observeDrops reruns when the tab strip mounts", async () => {
    const f = fixture();
    const [scroller, setScroller] = createSignal<HTMLDivElement | undefined>(undefined);
    const controller = {
      begin: vi.fn(async () => "window-after-mount"),
      move: vi.fn(async () => true),
      finish: vi.fn(async () => true),
      cancel: vi.fn(async () => true),
    };
    let drag!: ReturnType<typeof createFilesTabDrag>;
    const dispose = createRoot((stop) => {
      drag = createFilesTabDrag({
        projectId: () => PROJECT,
        state: () => projectFilesState(PROJECT),
        filesRoots: () => [],
        tabsElement: scroller,
        scrollerElement: scroller,
        closeBuffer: f.close,
        fileTabWindowDrag: () => controller,
        openInNewWindow: () => undefined,
        onFileTabMovedOut: () => f.moved,
      });
      drag.observeDrops();
      return stop;
    });
    try {
      flush();
      // Mount the tab strip after initial empty render, triggering observeDrops cleanup and rerun.
      const strip = document.createElement("div");
      strip.getBoundingClientRect = () => new DOMRect(0, 0, 200, 30);
      const tab = document.createElement("div");
      Object.assign(tab, { setPointerCapture() {}, hasPointerCapture: () => false, releasePointerCapture() {} });
      strip.append(tab);
      document.body.append(strip);
      setScroller(strip);
      flush();

      tab.addEventListener("pointerdown", (event) => drag.onTabPointerDown(f.key, event));
      tab.dispatchEvent(new PointerEvent("pointerdown", { button: 0, pointerId: 1, clientX: 10, clientY: 10 }));
      window.dispatchEvent(new PointerEvent("pointermove", { pointerId: 1, clientX: 10, clientY: 100, screenX: 20, screenY: 200 }));
      window.dispatchEvent(new PointerEvent("pointerup", { pointerId: 1, clientX: 10, clientY: 100, screenX: 20, screenY: 200 }));

      await vi.waitFor(() => expect(f.moved).toHaveBeenCalledWith(f.key));
      expect(f.close).toHaveBeenCalledWith(f.key);
    } finally {
      dispose();
    }
  });

  it("does not close a reopened tab when a tokenless coordinate or openInNewWindow move finishes", async () => {
    // 1. Tokenless coordinate pull-off: close and reopen while controller.finish is pending.
    const f = fixture();
    const finishing = deferred<boolean>();
    const controller = {
      begin: vi.fn(async () => "window-reopen"),
      move: vi.fn(async () => true),
      finish: vi.fn(() => finishing.promise),
      cancel: vi.fn(async () => true),
    };
    const finish = coordinateDrag(f, controller);
    finish();
    await vi.waitFor(() => expect(controller.finish).toHaveBeenCalledOnce());

    await closeFilesBuffer(PROJECT, f.key, { discardDraft: true });
    expect(projectFilesState(PROJECT).byKey[f.key]).toBeUndefined();
    const reopenedKey = openFilesBuffer(PROJECT, { rootId: "root", rootLabel: "Root", path: "draft.txt", intent: "permanent" });
    expect(reopenedKey).toBe(f.key);

    finishing.resolve(true);
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
    expect(f.close).not.toHaveBeenCalled();
    expect(f.moved).not.toHaveBeenCalled();

    // 2. openInNewWindow pull-off: close and reopen while openInNewWindow is pending.
    const opening = deferred<void>();
    const close2 = vi.fn(async (): Promise<FilesBufferRelease> => "released");
    const moved2 = vi.fn();
    const strip = document.createElement("div");
    strip.getBoundingClientRect = () => new DOMRect(0, 0, 200, 30);
    const tab = document.createElement("div");
    Object.assign(tab, { setPointerCapture() {}, hasPointerCapture: () => false, releasePointerCapture() {} });
    strip.append(tab);
    document.body.append(strip);
    const drag = createFilesTabDrag({
      projectId: () => PROJECT,
      state: () => projectFilesState(PROJECT),
      filesRoots: () => [],
      tabsElement: () => strip,
      scrollerElement: () => strip,
      closeBuffer: close2,
      fileTabWindowDrag: () => undefined,
      openInNewWindow: () => () => opening.promise,
      onFileTabMovedOut: () => moved2,
    });
    tab.addEventListener("pointerdown", (event) => drag.onTabPointerDown(reopenedKey, event));
    tab.dispatchEvent(new PointerEvent("pointerdown", { button: 0, pointerId: 2, clientX: 10, clientY: 10 }));
    window.dispatchEvent(new PointerEvent("pointermove", { pointerId: 2, clientX: 10, clientY: 100, screenX: 20, screenY: 200 }));
    window.dispatchEvent(new PointerEvent("pointerup", { pointerId: 2, clientX: 10, clientY: 100, screenX: 20, screenY: 200 }));

    await closeFilesBuffer(PROJECT, reopenedKey, { discardDraft: true });
    expect(projectFilesState(PROJECT).byKey[reopenedKey]).toBeUndefined();
    openFilesBuffer(PROJECT, { rootId: "root", rootLabel: "Root", path: "draft.txt", intent: "permanent" });
    opening.resolve(undefined);
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
    expect(close2).not.toHaveBeenCalled();
    expect(moved2).not.toHaveBeenCalled();
  });

  it("still closes the original tab after a successful move when its content was suspended", async () => {
    const f = fixture();
    const finishing = deferred<boolean>();
    const controller = {
      begin: vi.fn(async () => "window-suspended"),
      move: vi.fn(async () => true),
      finish: vi.fn(() => finishing.promise),
      cancel: vi.fn(async () => true),
    };
    const finish = coordinateDrag(f, controller);
    finish();
    await vi.waitFor(() => expect(controller.finish).toHaveBeenCalledOnce());

    // Suspending changes payloadGeneration without changing the tab's opening identity.
    suspendFilesBufferContent(PROJECT, f.key);
    finishing.resolve(true);

    await vi.waitFor(() => expect(f.moved).toHaveBeenCalledWith(f.key));
    expect(f.close).toHaveBeenCalledWith(f.key);
  });

  it("keeps the tab open when pull-off has no openInNewWindow callback", async () => {
    const f = fixture();
    applyFilesBufferDraft(PROJECT, f.key, "latest draft");
    const strip = document.createElement("div");
    strip.getBoundingClientRect = () => new DOMRect(0, 0, 200, 30);
    const tab = document.createElement("div");
    Object.assign(tab, { setPointerCapture() {}, hasPointerCapture: () => false, releasePointerCapture() {} });
    strip.append(tab);
    document.body.append(strip);
    const drag = createFilesTabDrag({
      projectId: () => PROJECT,
      state: () => projectFilesState(PROJECT),
      filesRoots: () => [],
      tabsElement: () => strip,
      scrollerElement: () => strip,
      closeBuffer: f.close,
      fileTabWindowDrag: () => undefined,
      openInNewWindow: () => undefined,
      onFileTabMovedOut: () => f.moved,
    });
    tab.addEventListener("pointerdown", (event) => drag.onTabPointerDown(f.key, event));
    tab.dispatchEvent(new PointerEvent("pointerdown", { button: 0, pointerId: 3, clientX: 10, clientY: 10 }));
    window.dispatchEvent(new PointerEvent("pointermove", { pointerId: 3, clientX: 10, clientY: 100, screenX: 20, screenY: 200 }));
    window.dispatchEvent(new PointerEvent("pointerup", { pointerId: 3, clientX: 10, clientY: 100, screenX: 20, screenY: 200 }));
    await Promise.resolve();
    await Promise.resolve();

    expect(f.close).not.toHaveBeenCalled();
    expect(f.moved).not.toHaveBeenCalled();
    const source = required(projectFilesState(PROJECT).byKey[f.key]);
    expect(source.dirty).toBe(true);
    expect(filesBufferText(source)).toBe("latest draft");
  });
});
