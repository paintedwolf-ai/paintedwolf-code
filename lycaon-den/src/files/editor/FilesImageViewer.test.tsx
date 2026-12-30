import { stubClient } from "../../test/client-fixture.ts";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { applyFilesBufferLoad } from "../documents/project-files-buffer-io.ts";
import { setFilesStore, projectFilesState } from "../documents/files-buffer-state.ts";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { FilesImageViewer } from "./FilesImageViewer.tsx";
import { createSignal } from "solid-js";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import {
  ROOTS,
  loadedBuffer,
  resetProjectFilesViewTest,
} from "../components/project-files-view-test-harness.ts";

describe("FilesImageViewer workspace binding", () => {
  beforeEach(() => {
    resetProjectFilesViewTest();
    sessionStorage.removeItem("den.files.imageZoomMode");
  });
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    sessionStorage.removeItem("den.files.imageZoomMode");
  });

  it("waits for decoding and reuses the image across resident activation", async () => {
    let finishDecode!: () => void;
    let loaded!: () => void;
    class ImageDecode {
      onload?: () => void;
      naturalWidth = 100;
      naturalHeight = 50;
      set src(_value: string) { loaded = () => this.onload?.(); }
      decode() { return new Promise<void>((resolve) => { finishDecode = resolve; }); }
    }
    vi.stubGlobal("Image", ImageDecode);
    const [active, setActive] = createSignal(true);
    const buffer = loadedBuffer({ path: "logo.png", kind: "image" });
    const fetch = vi.fn(async () => new Blob(["image"]));
    const client = stubClient({ getProjectSourceRaw: fetch });
    render(() => <ResidentPresenceProvider presence={active() ? "active" : "idle"}>
      <FilesImageViewer projectId="p1" buffer={buffer} roots={ROOTS} client={client}
        onInnerLayerChange={vi.fn()} onRevealSegment={vi.fn()} />
    </ResidentPresenceProvider>);
    await waitFor(() => expect(loaded).toBeDefined());
    loaded();
    expect(screen.queryByTestId("files-image-img")).toBeNull();
    finishDecode();
    const image = await screen.findByTestId("files-image-img");
    setActive(false);
    setActive(true);
    await Promise.resolve();
    expect(fetch).toHaveBeenCalledOnce();
    expect(screen.getByTestId("files-image-img")).toBe(image);
    expect(image.getAttribute("width")).toBe("100");
  });

  it("keeps the decoded image painted until refreshed bytes are decoded", async () => {
    const pending: Decode[] = [];
    let releaseSecondDecode!: () => void;
    let decodeCall = 0;
    class Decode {
      onload?: () => void;
      onerror?: () => void;
      naturalWidth = 100;
      naturalHeight = 50;
      set src(_value: string) { pending.push(this); }
      decode() {
        decodeCall++;
        if (decodeCall === 1) return Promise.resolve();
        return new Promise<void>((resolve) => { releaseSecondDecode = resolve; });
      }
    }
    let serial = 0;
    vi.stubGlobal("Image", Decode);
    vi.stubGlobal("URL", {
      createObjectURL: () => `blob:image-${++serial}`,
      revokeObjectURL: vi.fn(),
    });
    const buffer = loadedBuffer({ path: "logo.png", kind: "image" });
    render(() => <FilesImageViewer projectId="p1" buffer={buffer} roots={ROOTS}
      client={stubClient({ getProjectSourceRaw: async () => new Blob(["image"]) })}
      onInnerLayerChange={vi.fn()} onRevealSegment={vi.fn()} />);
    await waitFor(() => expect(pending).toHaveLength(1));
    expect(screen.queryByTestId("files-image-img")).toBeNull();
    pending[0]!.onload?.();
    const image = await screen.findByTestId("files-image-img");
    expect(image.getAttribute("src")).toBe("blob:image-1");
    applyFilesBufferLoad("p1", buffer.key, {
      file_id: "", version_id: "", workspace_id: "workspace-1", workspace_kind: "project",
      path: "logo.png", content: "", binary: true, over_limit: false, writable: true,
      size_bytes: 100, mime: "image/png",
    });
    await waitFor(() => expect(pending).toHaveLength(2));
    pending[1]!.onload?.();
    await Promise.resolve();
    // While second decode is still pending, the first decoded image stays painted.
    expect(screen.getByTestId("files-image-img").getAttribute("src")).toBe("blob:image-1");
    releaseSecondDecode();
    await waitFor(() => expect(screen.getByTestId("files-image-img").getAttribute("src")).toBe("blob:image-2"));
    expect(image.getAttribute("src")).toBe("blob:image-1");
    expect(screen.queryByTestId("files-image-loading")).toBeNull();
    pending[1]!.onload?.();
    await waitFor(() => expect(image.getAttribute("src")).toBe("blob:image-2"));
    expect(screen.getByTestId("files-image-img")).toBe(image);
    expect(image.getAttribute("src")).toBe("blob:image-2");
  });

  it("reloads image bytes in the bound checkout and keeps keyboard focus during zoom", async () => {
    const buffer = loadedBuffer({ path: "logo.png", kind: "image" });
    setFilesStore("p1", (state) => {
      state.byKey[buffer.key]!.worktreeId = "image-checkout";
    });
    const getProjectSourceRaw = vi.fn(async () => new Blob(["image"], { type: "image/png" }));
    render(() => <FilesImageViewer projectId="p1" buffer={buffer} roots={ROOTS}
      client={stubClient({ getProjectSourceRaw })}
      onInnerLayerChange={vi.fn()} onRevealSegment={vi.fn()} />);
    await waitFor(() => expect(getProjectSourceRaw).toHaveBeenCalledOnce());
    expect(getProjectSourceRaw).toHaveBeenLastCalledWith("p1", "logo.png", expect.objectContaining({
      rootId: "r1", worktreeId: "image-checkout",
    }));
    const stage = screen.getByTestId("files-image-stage");
    const viewport = stage.querySelector<HTMLElement>('[role="img"][tabindex="0"]')!;
    viewport.focus();
    fireEvent.dblClick(viewport);
    await waitFor(() => expect(stage.classList.contains("den-files-image__stage--actual")).toBe(true));
    expect(document.activeElement).toBe(viewport);
    fireEvent.keyDown(viewport, { key: "ArrowDown" });
    expect(viewport.scrollTop).toBe(40);
    applyFilesBufferLoad("p1", buffer.key, {
      file_id: "", version_id: "", workspace_id: "workspace-1", workspace_kind: "project",
      path: "logo.png", content: "", binary: true, over_limit: false, writable: true,
      size_bytes: 100, mime: "image/png",
    });
    await waitFor(() => expect(getProjectSourceRaw).toHaveBeenCalledTimes(2));
    expect(getProjectSourceRaw).toHaveBeenLastCalledWith("p1", "logo.png", expect.objectContaining({
      rootId: "r1", worktreeId: "image-checkout",
    }));
    expect(document.activeElement).toBe(viewport);
  });

  it("renders the read-only worker document banner for worker images", async () => {
    const key = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "logo.png",
      intent: "permanent",
      kind: "image",
      workspaceKey: "ws-1",
      incarnation: "inc-1",
      workerLabel: "Audit imports",
      jobId: "job-1",
    });
    const buffer = projectFilesState("p1").byKey[key];
    expect(buffer).toBeDefined();
    if (!buffer) return;
    const onOpenProjectFile = vi.fn();
    const onOpenWorker = vi.fn();
    render(() => (
      <FilesImageViewer
        projectId="p1"
        sessionId="chat-1"
        buffer={buffer}
        roots={ROOTS}
        client={stubClient({ getProjectSourceRaw: async () => new Blob(["png"]) })}
        onInnerLayerChange={vi.fn()}
        onRevealSegment={vi.fn()}
        onOpenProjectFile={onOpenProjectFile}
        onOpenWorker={onOpenWorker}
        onReload={vi.fn()}
      />
    ));
    expect(screen.getByTestId("files-editor-worker-banner")).toBeTruthy();
    fireEvent.click(screen.getByTestId("files-editor-worker-open-worker"));
    expect(onOpenWorker).toHaveBeenCalledWith("job-1");
    fireEvent.click(screen.getByTestId("files-editor-worker-open-project"));
    expect(onOpenProjectFile).toHaveBeenCalledOnce();
  });

  it("refuses to read project image bytes when a worker buffer lacks workspaceKey", async () => {
    const buffer = loadedBuffer({ path: "logo.png", kind: "image" });
    setFilesStore("p1", (state) => {
      const target = state.byKey[buffer.key];
      if (!target) return;
      target.jobId = "job-1";
      target.workspaceKey = undefined;
    });
    const getProjectSourceRaw = vi.fn(async () => new Blob(["image"], { type: "image/png" }));
    render(() => <FilesImageViewer projectId="p1" buffer={buffer} roots={ROOTS}
      client={stubClient({ getProjectSourceRaw })}
      onInnerLayerChange={vi.fn()} onRevealSegment={vi.fn()} />);
    await waitFor(() => expect(screen.queryByTestId("files-image-loading")).toBeNull());
    expect(screen.queryByTestId("files-image-img")).toBeNull();
    expect(getProjectSourceRaw).not.toHaveBeenCalled();
  });

  it("passes workspaceKey and expectedIncarnation when loading a worker image", async () => {
    const buffer = loadedBuffer({ path: "logo.png", kind: "image" });
    setFilesStore("p1", (state) => {
      const target = state.byKey[buffer.key];
      if (!target) return;
      target.jobId = "job-1";
      target.workspaceKey = "ws-key-1";
      target.incarnation = "inc-1";
    });
    const getProjectSourceRaw = vi.fn(async () => new Blob(["image"], { type: "image/png" }));
    render(() => <FilesImageViewer projectId="p1" buffer={buffer} roots={ROOTS}
      client={stubClient({ getProjectSourceRaw })}
      onInnerLayerChange={vi.fn()} onRevealSegment={vi.fn()} />);
    await waitFor(() => expect(getProjectSourceRaw).toHaveBeenCalledOnce());
    expect(getProjectSourceRaw).toHaveBeenLastCalledWith("p1", "logo.png", expect.objectContaining({
      rootId: "r1",
      workspaceKey: "ws-key-1",
      expectedIncarnation: "inc-1",
    }));
  });

  it("copies the worker path format for a worker image and does not show Copied when clipboard fails", async () => {
    const writeText = vi.fn(async () => undefined);
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText },
      configurable: true,
    });
    const buffer = loadedBuffer({ path: "assets/logo.png", kind: "image" });
    setFilesStore("p1", (state) => {
      const target = state.byKey[buffer.key];
      if (!target) return;
      target.jobId = "job-1";
      target.workspaceKey = "ws-key-1";
      target.incarnation = "inc-1";
      target.workerLabel = "Audit imports";
      target.workerDisplayPrefix = "@R2/";
    });
    render(() => <FilesImageViewer projectId="p1" buffer={buffer} roots={ROOTS}
      client={stubClient({ getProjectSourceRaw: vi.fn(async () => new Blob(["image"], { type: "image/png" })) })}
      onInnerLayerChange={vi.fn()} onRevealSegment={vi.fn()} />);

    const copyBtn = screen.getByTestId("files-image-copy-toolbar");
    fireEvent.click(copyBtn);
    await waitFor(() => expect(writeText).toHaveBeenCalledWith("Audit imports: @R2/assets/logo.png"));
    await waitFor(() => expect(copyBtn.classList.contains("den-files-editor__tool--ok")).toBe(true));

    // When clipboard write fails on a fresh viewer, Copied feedback must not appear.
    cleanup();
    const failWrite = vi.fn(async () => { throw new Error("clipboard denied"); });
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText: failWrite },
      configurable: true,
    });
    render(() => <FilesImageViewer projectId="p1" buffer={buffer} roots={ROOTS}
      client={stubClient({ getProjectSourceRaw: vi.fn(async () => new Blob(["image"], { type: "image/png" })) })}
      onInnerLayerChange={vi.fn()} onRevealSegment={vi.fn()} />);
    const failBtn = screen.getByTestId("files-image-copy-toolbar");
    fireEvent.click(failBtn);
    await waitFor(() => expect(failWrite).toHaveBeenCalledOnce());
    await Promise.resolve();
    expect(failBtn.classList.contains("den-files-editor__tool--ok")).toBe(false);
  });

});
