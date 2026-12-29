import { flush } from "solid-js";
import { assertNamedControl } from "../../../test/controls.ts";
import { diffViewerFixture } from "../../../test/source-reader-fixture.ts";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { DiffViewerDrawer } from "./DiffViewerDrawer.tsx";
import { createNoticeStore, registerNoticePublisher } from "../../../notices/notice-store.ts";
import { resetDiffViewerForTests } from "../../../platform/navigation/in-app-diff.ts";
import { syncDisplayPrefsFromSnapshot } from "../../../settings/appearance/display-prefs.ts";
import { setAppStateSnapshot } from "../../../store/app-state-snapshot.ts";
import { EMPTY_APP_STATE_V1 } from "../../../../shared/app-state-types.ts";

vi.mock("../../../platform/runtime.ts", async (original) => ({
  ...await original<typeof import("../../../platform/runtime.ts")>(),
  isTauriRuntime: () => true, tauriPlatform: () => "macos",
}));
const tauriInvoke = vi.hoisted(() => vi.fn(async (..._args: unknown[]) => undefined));
vi.mock("@tauri-apps/api/core", () => ({
  invoke: (...args: unknown[]) => tauriInvoke(...args),
}));
vi.mock("@tauri-apps/api/window", () => ({ getCurrentWindow: () => ({ label: "main" }) }));
vi.mock("../../../platform/persistence/app-state.ts", async (original) => ({
  ...await original<typeof import("../../../platform/persistence/app-state.ts")>(),
  patchAppState: vi.fn(async (_patch: unknown, optimistic: unknown) => optimistic),
}));

const openInExternalEditor = vi.hoisted(() =>
  vi.fn(async () => ({ status: "opened" })),
);
const revealInFileManager = vi.hoisted(() =>
  vi.fn(async () => ({ status: "revealed" })),
);
const addToChat = vi.hoisted(() =>
  vi.fn(async (..._args: unknown[]) => ({ ok: true })),
);

vi.mock("../../../platform/navigation/external-source.ts", () => ({
  openInExternalEditor: (...args: unknown[]) =>
    openInExternalEditor(...(args as Parameters<typeof openInExternalEditor>)),
}));

vi.mock("../../../platform/files/reveal-in-file-manager.ts", async (importOriginal) => {
  const actual =
    await importOriginal<typeof import("../../../platform/files/reveal-in-file-manager.ts")>();
  return {
    ...actual,
    revealInFileManager: (...args: Parameters<typeof revealInFileManager>) =>
      revealInFileManager(...args),
  };
});

vi.mock("../../../chat/composer/add-to-chat.ts", () => ({
  addToChat: (ref: unknown, options?: unknown) =>
    options === undefined ? addToChat(ref) : addToChat(ref, options),
}));

describe("DiffViewerDrawer", () => {
  beforeEach(() => {
    resetDiffViewerForTests();
    setAppStateSnapshot({ ...EMPTY_APP_STATE_V1 });
    syncDisplayPrefsFromSnapshot();
    document.body.innerHTML = "";
    openInExternalEditor.mockClear();
    revealInFileManager.mockClear();
    addToChat.mockClear();
    tauriInvoke.mockReset();
    tauriInvoke.mockResolvedValue(undefined);
    registerNoticePublisher(null);
  });

  it("renders an in-hand diff payload with the diff view and New file badge", async () => {
    render(() => (
      <DiffViewerDrawer
        request={diffViewerFixture({
          projectId: "p1",
          path: "src/new-file.ts",
          before: null,
          after: "const v = 2;\n",
        })}
        rootRefs={[]}
      />
    ));
    expect(screen.getByTestId("diff-viewer-path").textContent).toContain(
      "new-file.ts",
    );
    expect(screen.getByTestId("diff-viewer-path").getAttribute("data-file-change")).toBe("added");
    await waitFor(() => expect(document.querySelectorAll(".cm-den-reader .cm-line").length).toBeGreaterThan(0));
    expect(document.querySelector(".cm-den-reader-add"), screen.getByTestId("diff-viewer-body").textContent ?? "").toBeNull();
    expect(screen.getByTestId("diff-viewer-split")).toHaveProperty("disabled", true);
    expect(screen.queryByTestId("files-editor")).toBeNull();
  });

  it("shows a deleted file's last contents as removed lines, without a side to split", async () => {
    render(() => (
      <DiffViewerDrawer
        request={diffViewerFixture({ projectId: "p1", path: "src/gone.ts", before: "a\nb\n", after: null })}
        rootRefs={[]}
      />
    ));
    expect(screen.getByTestId("diff-viewer-path").getAttribute("data-file-change")).toBe("deleted");
    expect(screen.getByTestId("diff-viewer-split")).toHaveProperty("disabled", true);
    await waitFor(() => expect(document.querySelectorAll(".cm-den-reader-delete"), screen.getByTestId("diff-viewer-body").textContent ?? "").toHaveLength(2));
  });

  it("keeps an edit to an existing file tinted as a diff", async () => {
    render(() => (
      <DiffViewerDrawer
        request={diffViewerFixture({ projectId: "p1", path: "src/app.ts", before: "a\n", after: "b\n" })}
        rootRefs={[]}
      />
    ));
    expect(screen.getByTestId("diff-viewer-path").hasAttribute("data-file-change")).toBe(false);
    expect(screen.getByTestId("diff-viewer-split")).toHaveProperty("disabled", false);
    await waitFor(() => expect(document.querySelector(".cm-den-reader-add"), screen.getByTestId("diff-viewer-body").textContent ?? "").toBeTruthy());
  });

  it("offers Reveal and Open in editor in the more menu with a resolved absolutePath", async () => {
    render(() => (
      <DiffViewerDrawer
        request={diffViewerFixture({
          projectId: "p1",
          path: "src/app.ts",
          before: "a",
          after: "b",
          absolutePath: "/repo/src/app.ts",
          rootId: "r1",
        })}
        rootRefs={[{ id: "r1", path: "/repo" }]}
      />
    ));
    fireEvent.click(screen.getByTestId("diff-viewer-more"));
    flush();
    fireEvent.click(await screen.findByTestId("open-in-menu"));
    flush();
    fireEvent.click(await screen.findByTestId("open-in-editor"));
    flush();
    expect(openInExternalEditor).toHaveBeenCalledOnce();

    fireEvent.click(screen.getByTestId("diff-viewer-more"));
    flush();
    fireEvent.click(await screen.findByTestId("open-in-menu"));
    flush();
    fireEvent.click(await screen.findByTestId("open-in-file-manager"));
    flush();
    expect(revealInFileManager).toHaveBeenCalledWith(
      "/repo/src/app.ts",
      ["/repo"],
      { projectId: "p1" },
    );

    fireEvent.click(screen.getByTestId("diff-viewer-more"));
    flush();
    fireEvent.click(await screen.findByTestId("diff-viewer-add-to-chat"));
    flush();
    expect(addToChat).toHaveBeenCalledWith({
      kind: "path-file",
      projectId: "p1",
      rootId: "r1",
      path: "src/app.ts",
      name: "app.ts",
    });
  });

  it("hides the more menu without an absolutePath", () => {
    render(() => (
      <DiffViewerDrawer
        request={diffViewerFixture({ path: "src/app.ts", before: "a", after: "b" })}
        rootRefs={[]}
      />
    ));
    expect(screen.queryByTestId("diff-viewer-more")).toBeNull();
  });

  it("opens copy variants from right-click on Copy path", async () => {
    render(() => (
      <DiffViewerDrawer
        request={diffViewerFixture({
          projectId: "p1",
          path: "src/app.ts",
          before: "a",
          after: "b",
          absolutePath: "/repo/src/app.ts",
        })}
        rootRefs={[]}
      />
    ));
    const copy = assertNamedControl(screen.getByTestId("diff-viewer-copy"), "button");
    expect(copy.hasAttribute("aria-haspopup")).toBe(false);
    fireEvent.contextMenu(copy);
    expect(await screen.findByTestId("diff-viewer-copy-path")).toBeTruthy();
    expect(copy.hasAttribute("aria-expanded")).toBe(false);
    expect(screen.getByTestId("diff-viewer-copy-relative-path")).toBeTruthy();
    expect(screen.getByTestId("diff-viewer-copy-file-name")).toBeTruthy();
  });

  it("toggles the diff layout between unified and split", async () => {
    render(() => (
      <DiffViewerDrawer
        request={diffViewerFixture({ projectId: "p1", path: "a.ts", before: "a", after: "b" })}
        rootRefs={[]}
      />
    ));
    const unified = screen.getByTestId("diff-viewer-unified");
    const split = screen.getByTestId("diff-viewer-split");
    expect(unified.getAttribute("aria-pressed")).toBe("true");
    fireEvent.click(split);
    flush();
    await waitFor(() => {
      expect(split.getAttribute("aria-pressed")).toBe("true");
    });
    expect(unified.getAttribute("aria-pressed")).toBe("false");
    await waitFor(() => expect(document.querySelectorAll(".cm-editor")).toHaveLength(2));
    fireEvent.click(unified);
    flush();
    await waitFor(() => expect(document.querySelectorAll(".cm-editor")).toHaveLength(1));
  });

  it("reveals the diff's root-addressed path and dismisses the overlay", async () => {
    const { registerOpenSourceSink, registerOpenSourceProjectLookup } = await import("../../../platform/navigation/open-source.ts");
    const { openDiffViewer, diffViewerRequest } = await import("../../../platform/navigation/in-app-diff.ts");
    const request = { projectId: "p1", rootId: "r1", path: "src/app.ts", absolutePath: "/repo/src/app.ts", before: "a", after: "b" };
    const sink = vi.fn();
    const stop = registerOpenSourceSink(sink);
    const stopLookup = registerOpenSourceProjectLookup(() => ({ roots: [{ id: "r1", path: "/repo" }] }));
    try {
      openDiffViewer(diffViewerFixture(request));
      render(() => <DiffViewerDrawer request={diffViewerFixture(request)} rootRefs={[{ id: "r1", path: "/repo" }]} />);
      fireEvent.click(screen.getByTestId("diff-viewer-more"));
      flush();
      fireEvent.click(await screen.findByTestId("diff-viewer-reveal-tree"));
      flush();
      expect(sink).toHaveBeenCalledWith(expect.objectContaining({ action: "reveal", rootId: "r1", path: "src/app.ts" }));
      await waitFor(() => expect(diffViewerRequest()).toBeNull());
    } finally { stop(); stopLookup(); }
  });

  it("does not mark path copied and publishes a notice when clipboard write is refused", async () => {
    const store = createNoticeStore();
    registerNoticePublisher(store);
    tauriInvoke.mockRejectedValueOnce(new Error("clipboard refused"));
    try {
      render(() => (
        <DiffViewerDrawer
          request={diffViewerFixture({ projectId: "p1", path: "src/app.ts", before: "a\n", after: "b\n" })}
          rootRefs={[]}
        />
      ));
      const copyBtn = screen.getByTestId("diff-viewer-copy");
      fireEvent.click(copyBtn);
      await waitFor(() =>
        expect(tauriInvoke).toHaveBeenCalledWith("write_clipboard_text", { text: "src/app.ts" }),
      );
      await Promise.resolve();
      expect(copyBtn.classList.contains("den-diff-viewer__tool--ok")).toBe(false);
      const notices = [...store.index().values()].flat();
      expect(notices).toHaveLength(1);
      expect(notices[0]?.title).toBe("Copy failed");

      fireEvent.click(copyBtn);
      await waitFor(() =>
        expect(copyBtn.classList.contains("den-diff-viewer__tool--ok")).toBe(true),
      );
    } finally {
      registerNoticePublisher(null);
    }
  });
});
