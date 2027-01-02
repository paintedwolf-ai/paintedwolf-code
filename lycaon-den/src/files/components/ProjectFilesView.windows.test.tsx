import { EditorView } from "@codemirror/view";
import { required } from "../../test/at.ts";
import { flush } from "solid-js";
import "../../test/document-outbox-fixture.ts";
import { PROJECT, ROOTS, deferred, loadedBuffer, resetProjectFilesViewTest, filesViewTestFakes, waitForFilesStageReady } from "./project-files-view-test-harness.ts";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor } from "@solidjs/testing-library";
import { ProjectFilesView } from "./ProjectFilesView.tsx";
import { createAppStore } from "../../store/app-state.ts";
import { recordOutsideRoot } from "../source/outside-namespace.ts";
import { closeFilesBuffer, resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
import { filesBufferText, projectFilesState } from "../documents/files-buffer-state.ts";
import { fileBufferKey } from "./project-files-model.ts";
import { resetAppStateSnapshotForTests, setAppStateSnapshot } from "../../store/app-state-snapshot.ts";

const { fileTabDragListeners, fileTabTransfer } = filesViewTestFakes();

describe("ProjectFilesView stage chrome", () => {
  beforeEach(resetProjectFilesViewTest);
  afterEach(() => vi.useRealTimers());

  it("does not restore workspace tabs in a file-addressed peer", async () => {
    resetProjectFilesForTests();
    setAppStateSnapshot({
      version: 1,
      recents: [],
      filesHotExit: {
        byProject: {
          [PROJECT]: {
            buffers: [
              {
                rootId: "r1",
                path: "src/other.ts",
                rootLabel: "repo",
                kind: "text",
              },
            ],
          },
        },
      },
    });
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const peer = render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={ROOTS}
        restoreHotExit={false}
      />
    ));
    await waitForFilesStageReady();
    expect(projectFilesState(PROJECT).order).toEqual([]);
    peer.unmount();

    // Control: the same snapshot restores when hot-exit restoration is enabled.
    const primary = render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={ROOTS}
        restoreHotExit={true}
      />
    ));
    await waitForFilesStageReady();
    expect(projectFilesState(PROJECT).order).toEqual([
      fileBufferKey("r1", "src/other.ts"),
    ]);
    primary.unmount();
    resetAppStateSnapshotForTests();
  });

  it("shows pull-off feedback, cancels it on reentry, and moves the tab to a window at the drop", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const buffer = loadedBuffer({ path: "src/pulled-off.ts" });
    const onOpenInNewWindow = vi.fn();
    render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={ROOTS}
        onOpenInNewWindow={onOpenInNewWindow}
      />
    ));
    await waitForFilesStageReady();
    const tab = screen.getByTestId("files-tab").closest(".den-files-tab")!;

    tab.dispatchEvent(
      new MouseEvent("pointerdown", {
        button: 0,
        clientX: 40,
        clientY: 4,
        bubbles: true,
      }),
    );
    window.dispatchEvent(
      new MouseEvent("pointermove", { clientX: 45, clientY: 60 }),
    );
    flush();
    expect(screen.getByTestId("files-tab-pull-preview").textContent).toContain(
      "pulled-off.ts",
    );

    window.dispatchEvent(
      new MouseEvent("pointermove", { clientX: 0, clientY: 0 }),
    );
    flush();
    expect(screen.queryByTestId("files-tab-pull-preview")).toBeNull();

    window.dispatchEvent(
      new MouseEvent("pointermove", { clientX: 50, clientY: 60 }),
    );
    window.dispatchEvent(
      new MouseEvent("pointerup", { screenX: 700, screenY: 420 }),
    );
    window.dispatchEvent(new MouseEvent("click", { bubbles: true }));

    await waitFor(() => expect(onOpenInNewWindow).toHaveBeenCalledWith(buffer.key, {
      x: 700,
      y: 420,
    }));
    flush();
    expect(screen.queryByTestId("files-tab-pull-preview")).toBeNull();
    await waitFor(() => {
      expect(projectFilesState(PROJECT).byKey[buffer.key]).toBeUndefined();
    });
  });

  it("hands a pull-off to a native destination window and finalizes it on release", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const buffer = loadedBuffer({ path: "src/native-drag.ts" });
    const onOpenInNewWindow = vi.fn();
    const onFileTabMovedOut = vi.fn();
    const fileTabWindowDrag = {
      begin: vi.fn(async () => "file:native-drag:1"),
      move: vi.fn(async () => true),
      finish: vi.fn(async () => true),
      cancel: vi.fn(async () => true),
    };
    render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={ROOTS}
        onOpenInNewWindow={onOpenInNewWindow}
        fileTabWindowDrag={fileTabWindowDrag}
        onFileTabMovedOut={onFileTabMovedOut}
      />
    ));
    await waitForFilesStageReady();
    const tab = screen.getByTestId("files-tab").closest(".den-files-tab")!;

    tab.dispatchEvent(
      new MouseEvent("pointerdown", {
        button: 0,
        clientX: 40,
        clientY: 4,
        bubbles: true,
      }),
    );
    window.dispatchEvent(
      new MouseEvent("pointermove", {
        clientX: 50,
        clientY: 4,
        screenX: 680,
        screenY: 390,
      }),
    );
    await waitFor(() => {
      expect(fileTabWindowDrag.begin).toHaveBeenCalledWith(buffer.key, {
        x: 680,
        y: 390,
      });
      expect(fileTabWindowDrag.move).toHaveBeenCalled();
    });

    window.dispatchEvent(
      new MouseEvent("pointerup", { screenX: 700, screenY: 420 }),
    );
    window.dispatchEvent(new MouseEvent("click", { bubbles: true }));

    await waitFor(() => {
      expect(fileTabWindowDrag.finish).toHaveBeenCalledWith(
        "file:native-drag:1",
        { x: 700, y: 420 },
      );
      expect(projectFilesState(PROJECT).byKey[buffer.key]).toBeUndefined();
      expect(onFileTabMovedOut).toHaveBeenCalledWith(buffer.key);
    });
    expect(fileTabWindowDrag.cancel).not.toHaveBeenCalled();
    expect(onOpenInNewWindow).not.toHaveBeenCalled();
  });

  it("previews and accepts one tab dragged into this window's visible Files strip", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const existing = loadedBuffer({ path: "src/existing.ts" });
    render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={ROOTS}
      />
    ));
    await waitFor(() => expect(fileTabDragListeners.size).toBe(1));
    const event = {
      dragLabel: "file:incoming:1",
      projectId: PROJECT,
      rootId: "r1",
      path: "src/incoming.ts",
      title: "incoming.ts",
      positionX: 0,
      positionY: 0,
      transfer: false,
    };

    for (const listener of fileTabDragListeners) {
      listener({ ...event, phase: "hover" });
    }
    await waitFor(() =>
      expect(
        screen
          .getByTestId("files-tab")
          .closest(".den-files-tab")
          ?.classList.contains("den-files-tab--drop-before"),
      ).toBe(true),
    );

    for (const listener of fileTabDragListeners) {
      listener({ ...event, phase: "drop" });
    }
    const incomingKey = fileBufferKey("r1", "src/incoming.ts");
    await waitFor(() => {
      expect(projectFilesState(PROJECT).order).toEqual([
        incomingKey,
        existing.key,
      ]);
      expect(projectFilesState(PROJECT).activeKey).toBe(incomingKey);
    });
  });

  it("closes a provisional native destination when the tab reenters the strip", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const buffer = loadedBuffer({
      path: "src/native-cancel.ts",
      overLimit: true,
    });
    const fileTabWindowDrag = {
      begin: vi.fn(async () => "file:native-cancel:1"),
      move: vi.fn(async () => true),
      finish: vi.fn(async () => true),
      cancel: vi.fn(async () => true),
    };
    render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={ROOTS}
        fileTabWindowDrag={fileTabWindowDrag}
      />
    ));
    await waitForFilesStageReady();
    const tab = screen.getByTestId("files-tab").closest(".den-files-tab")!;

    tab.dispatchEvent(
      new MouseEvent("pointerdown", {
        button: 0,
        clientX: 40,
        clientY: 4,
        bubbles: true,
      }),
    );
    window.dispatchEvent(
      new MouseEvent("pointermove", {
        clientX: 50,
        clientY: 60,
        screenX: 680,
        screenY: 390,
      }),
    );
    await waitFor(() => expect(fileTabWindowDrag.move).toHaveBeenCalled());
    window.dispatchEvent(
      new MouseEvent("pointermove", { clientX: 0, clientY: 0 }),
    );

    await waitFor(() => {
      expect(fileTabWindowDrag.cancel).toHaveBeenCalledWith(
        "file:native-cancel:1",
      );
    });
    expect(fileTabWindowDrag.finish).not.toHaveBeenCalled();
    expect(projectFilesState(PROJECT).byKey[buffer.key]).toBeDefined();
    window.dispatchEvent(new MouseEvent("pointerup"));
    window.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  });

  it("keeps the source tab when a pulled-off window cannot be created", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const buffer = loadedBuffer({ path: "src/stays-put.ts" });
    const opening = deferred<void>();
    const onOpenInNewWindow = vi.fn(() => opening.promise);
    const moved = vi.fn();
    render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={ROOTS}
        onOpenInNewWindow={onOpenInNewWindow}
        onFileTabMovedOut={moved}
      />
    ));
    await waitForFilesStageReady();
    const host = await screen.findByTestId("files-editor-host");
    await waitFor(() => expect(projectFilesState(PROJECT).byKey[buffer.key]?.documentId).toBeTruthy());
    const view = await waitFor(() => required(EditorView.findFromDOM(host)));
    const draft = "unsaved " + view.state.doc.toString();
    view.dispatch({ changes: { from: 0, insert: "unsaved " }, userEvent: "input.type" });
    const source = () => required(projectFilesState(PROJECT).byKey[buffer.key]);
    await waitFor(() => expect(source().dirty).toBe(true));
    const tab = required(screen.getByTestId("files-tab").closest(".den-files-tab"));

    tab.dispatchEvent(
      new MouseEvent("pointerdown", {
        button: 0,
        clientX: 40,
        clientY: 4,
        bubbles: true,
      }),
    );
    window.dispatchEvent(
      new MouseEvent("pointermove", { clientX: 45, clientY: 60 }),
    );
    window.dispatchEvent(new MouseEvent("pointerup"));
    window.dispatchEvent(new MouseEvent("click", { bubbles: true }));

    await waitFor(() => expect(onOpenInNewWindow).toHaveBeenCalledOnce());
    expect(filesBufferText(source())).toBe(draft);
    expect(moved).not.toHaveBeenCalled();
    const failure = new Error("window refused");
    const debug = vi.spyOn(console, "debug");
    try {
      opening.reject(failure);
      await waitFor(() => expect(debug.mock.calls.some(args => args.includes(failure))).toBe(true));
      expect(source().dirty).toBe(true);
      expect(filesBufferText(source())).toBe(draft);
      expect(view.state.doc.toString()).toBe(draft);
      expect(tab.isConnected).toBe(true);
      expect(moved).not.toHaveBeenCalled();
    } finally {
      debug.mockRestore();
    }
  });
  it("carries a pulled-off tab with a native transfer and moves it out only when the shell commits", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const buffer = loadedBuffer({ path: "src/transferred.ts" });
    const onFileTabMovedOut = vi.fn();
    const fileTabWindowDrag = {
      begin: vi.fn(async () => "file:unused:1"),
      move: vi.fn(async () => true),
      finish: vi.fn(async () => true),
      cancel: vi.fn(async () => true),
      transfer: vi.fn(async () => "token-1"),
    };
    render(() => (
      <ProjectFilesView projectId={PROJECT} appStore={appStore} roots={ROOTS} fileTabWindowDrag={fileTabWindowDrag} onFileTabMovedOut={onFileTabMovedOut} />
    ));
    await waitForFilesStageReady();
    await waitFor(() => expect(fileTabTransfer.listeners.size).toBe(1));
    const tab = screen.getByTestId("files-tab").closest(".den-files-tab")!;
    tab.dispatchEvent(new MouseEvent("pointerdown", { button: 0, clientX: 40, clientY: 4, bubbles: true }));
    window.dispatchEvent(new MouseEvent("pointermove", { clientX: 45, clientY: 60 }));

    await waitFor(() => expect(fileTabTransfer.ready).toHaveBeenCalledWith("token-1"));
    expect(fileTabWindowDrag.transfer).toHaveBeenCalledWith(buffer.key);
    expect(fileTabWindowDrag.begin).not.toHaveBeenCalled();
    expect(screen.queryByTestId("files-tab-pull-preview")).toBeNull();
    expect(projectFilesState(PROJECT).byKey[buffer.key]).toBeDefined();

    for (const listener of fileTabTransfer.listeners) listener({ token: "other", outcome: "committed" });
    expect(projectFilesState(PROJECT).byKey[buffer.key]).toBeDefined();
    for (const listener of fileTabTransfer.listeners) listener({ token: "token-1", outcome: "committed" });
    await waitFor(() => {
      expect(projectFilesState(PROJECT).byKey[buffer.key]).toBeUndefined();
      expect(onFileTabMovedOut).toHaveBeenCalledWith(buffer.key);
    });
  });

  it("keeps the tab when a native transfer is cancelled, even before its token arrives", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const buffer = loadedBuffer({ path: "src/kept.ts" });
    let resolveToken!: (token: string) => void;
    const fileTabWindowDrag = {
      begin: vi.fn(async () => "file:unused:1"),
      move: vi.fn(async () => true),
      finish: vi.fn(async () => true),
      cancel: vi.fn(async () => true),
      transfer: vi.fn(() => new Promise<string>((resolve) => { resolveToken = resolve; })),
    };
    render(() => <ProjectFilesView projectId={PROJECT} appStore={appStore} roots={ROOTS} fileTabWindowDrag={fileTabWindowDrag} />);
    await waitForFilesStageReady();
    await waitFor(() => expect(fileTabTransfer.listeners.size).toBe(1));
    const tab = screen.getByTestId("files-tab").closest(".den-files-tab")!;
    tab.dispatchEvent(new MouseEvent("pointerdown", { button: 0, clientX: 40, clientY: 4, bubbles: true }));
    window.dispatchEvent(new MouseEvent("pointermove", { clientX: 45, clientY: 60 }));
    await waitFor(() => expect(fileTabWindowDrag.transfer).toHaveBeenCalled());

    for (const listener of fileTabTransfer.listeners) listener({ token: "token-2", outcome: "cancelled" });
    resolveToken("token-2");
    await Promise.resolve();
    await Promise.resolve();
    expect(fileTabTransfer.ready).not.toHaveBeenCalled();
    expect(projectFilesState(PROJECT).byKey[buffer.key]).toBeDefined();
  });

  it.each([
    { name: "moves the tab it picked up", reopened: false },
    { name: "leaves a tab reopened during the drag alone", reopened: true },
  ])("$name when no native drag takes over", async ({ reopened }) => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const buffer = loadedBuffer({ path: "src/held.ts" });
    const onOpenInNewWindow = vi.fn();
    render(() => <ProjectFilesView projectId={PROJECT} appStore={appStore} roots={ROOTS} onOpenInNewWindow={onOpenInNewWindow} />);
    await waitForFilesStageReady();
    const tab = screen.getByTestId("files-tab").closest(".den-files-tab")!;
    tab.dispatchEvent(new MouseEvent("pointerdown", { button: 0, clientX: 40, clientY: 4, bubbles: true }));
    window.dispatchEvent(new MouseEvent("pointermove", { clientX: 45, clientY: 60 }));
    if (reopened) {
      await closeFilesBuffer(PROJECT, buffer.key);
      expect(loadedBuffer({ path: "src/held.ts" }).key).toBe(buffer.key);
      flush();
    }
    window.dispatchEvent(new MouseEvent("pointerup", { screenX: 700, screenY: 420 }));
    // Moving a tab publishes its draft first, which settles within this turn of the event loop.
    await new Promise((resolve) => setTimeout(resolve, 0));
    if (reopened) {
      expect(onOpenInNewWindow).not.toHaveBeenCalled();
      expect(projectFilesState(PROJECT).byKey[buffer.key]).toBeDefined();
    } else {
      await waitFor(() => expect(projectFilesState(PROJECT).byKey[buffer.key]).toBeUndefined());
      expect(onOpenInNewWindow).toHaveBeenCalledOnce();
    }
  });

  it("selects a tab by click after another tab was dragged to a new place", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const first = loadedBuffer({ path: "src/first.ts" });
    const second = loadedBuffer({ path: "src/second.ts" });
    render(() => <ProjectFilesView projectId={PROJECT} appStore={appStore} roots={ROOTS} />);
    await waitForFilesStageReady();
    const tabFor = (key: string) => [...document.querySelectorAll<HTMLElement>(".den-files-tab")].find((tab) => tab.dataset.key === key)!;
    const press = (key: string) =>
      tabFor(key).dispatchEvent(new MouseEvent("pointerdown", { button: 0, clientX: 0, clientY: 0, bubbles: true }));

    press(second.key);
    window.dispatchEvent(new MouseEvent("pointermove", { clientX: -10, clientY: 0 }));
    window.dispatchEvent(new MouseEvent("pointerup", { clientX: -10, clientY: 0 }));
    flush();
    expect(projectFilesState(PROJECT).order).toEqual([second.key, first.key]);
    window.dispatchEvent(new MouseEvent("click", { bubbles: true }));

    press(first.key);
    window.dispatchEvent(new MouseEvent("pointerup", { clientX: 0, clientY: 0 }));
    tabFor(first.key).querySelector<HTMLElement>("[data-testid=files-tab]")!.click();
    flush();
    expect(projectFilesState(PROJECT).activeKey).toBe(first.key);
  });

  it("commits a delivered tab it opens and returns one it cannot open", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    loadedBuffer({ path: "src/existing.ts" });
    render(() => <ProjectFilesView projectId={PROJECT} appStore={appStore} roots={ROOTS} />);
    await waitFor(() => expect(fileTabDragListeners.size).toBe(1));
    const delivery = {
      phase: "drop",
      dragLabel: "token-3",
      projectId: PROJECT,
      rootId: "r1",
      path: "src/delivered.ts",
      title: "delivered.ts",
      positionX: 0,
      positionY: 0,
      transfer: true,
    };
    for (const listener of fileTabDragListeners) listener(delivery);
    await waitFor(() => expect(fileTabTransfer.commit).toHaveBeenCalledWith("token-3"));
    expect(projectFilesState(PROJECT).byKey[fileBufferKey("r1", "src/delivered.ts")]).toBeDefined();

    for (const listener of fileTabDragListeners) listener({ ...delivery, dragLabel: "token-4", rootId: "missing-root" });
    await waitFor(() => expect(fileTabTransfer.giveBack).toHaveBeenCalledWith("token-4"));
    expect(fileTabTransfer.commit).not.toHaveBeenCalledWith("token-4");

    // A file outside the project belongs to no project folder and opens by its ID.
    recordOutsideRoot(PROJECT, "outside");
    const outside = { ...delivery, rootId: "outside", path: "home/me/notes.md", title: "notes.md" };
    for (const listener of fileTabDragListeners) listener({ ...outside, dragLabel: "token-5", fileId: "outside-file" });
    await waitFor(() => expect(fileTabTransfer.commit).toHaveBeenCalledWith("token-5"));
    expect(Object.values(projectFilesState(PROJECT).byKey)).toContainEqual(expect.objectContaining({ rootId: "outside", fileId: "outside-file" }));
    for (const listener of fileTabDragListeners) listener({ ...outside, dragLabel: "token-6" });
    await waitFor(() => expect(fileTabTransfer.giveBack).toHaveBeenCalledWith("token-6"));
  });
});
