import { stubClient } from "../../test/client-fixture.ts";
import { render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush, Show } from "solid-js";
import { afterEach, describe, expect, it, onTestFinished, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import { resetInvocationRecordingStoreForTests } from "../../chat/visual/invocation-recording-store.ts";
import {
  applyPreviewEvent,
  resetLivePreviewStoreForTests,
} from "../../chat/visual/preview-store.ts";
import { clearVisualArtifactSrcs } from "../../chat/visual/visual-artifact-cache.ts";
import { InvocationRenderingSlot } from "./InvocationRenderingSlot.tsx";

function clientWithArtifacts(items: unknown[] = []): LycaonClient {
  return stubClient({
    watchPreview: vi.fn(async (
      _sessionId: string,
      req: { watching: boolean; page_id: string },
    ) => req),
    listSessionArtifacts: vi.fn(async () => ({ artifacts: items })),
    getSessionArtifact: vi.fn(async () => new Blob(["movie"], { type: "video/mp4" })),
  });
}

afterEach(() => {
  clearVisualArtifactSrcs();
  resetLivePreviewStoreForTests();
  resetInvocationRecordingStoreForTests();
});

describe("InvocationRenderingSlot", () => {
  it("renders only the preview for its ordered invocation", () => {
    const client = clientWithArtifacts();
    applyPreviewEvent({
      op: "frame",
      session_id: "sess",
      page_id: "page-1",
      assistant_message_id: "assistant-1",
      tool_call_id: "call-1",
      seq: 1,
      jpeg_b64: "invocation-frame",
    });

    render(() => (
      <>
        <InvocationRenderingSlot
          client={client}
          sessionId="sess"
          assistantMessageId="assistant-1"
          toolCallId="call-1"
        />
        <InvocationRenderingSlot
          client={client}
          sessionId="sess"
          assistantMessageId="assistant-2"
          toolCallId="call-2"
        />
      </>
    ));

    expect(screen.getAllByTestId("invocation-rendering-slot")).toHaveLength(1);
    expect(screen.getByTestId("invocation-rendering-slot").dataset.toolCallId).toBe("call-1");
  });

  it("hydrates a durable recording back into its originating invocation", async () => {
    const client = clientWithArtifacts([
      {
        id: "recording-1",
        session_id: "sess",
        mime: "video/mp4",
        source: "capture",
        page_id: "page-1",
        origin_message_id: "assistant-1",
        tool_call_id: "call-1",
        duration_ms: 5400,
        created_at: "2026-08-14T00:00:00Z",
      },
    ]);

    render(() => (
      <InvocationRenderingSlot
        client={client}
        sessionId="sess"
        assistantMessageId="assistant-1"
        toolCallId="call-1"
      />
    ));

    expect(await screen.findByTestId("live-tool-recording-player")).toBeTruthy();
    expect(client.listSessionArtifacts).toHaveBeenCalledWith("sess");
  });

  it("mirrors a worker-held live page only inside its parent task row", async () => {
    const client = clientWithArtifacts();
    applyPreviewEvent({
      op: "frame",
      session_id: "child",
      parent_session_id: "parent",
      page_id: "page-1",
      assistant_message_id: "worker-assistant",
      tool_call_id: "worker-call",
      seq: 1,
      jpeg_b64: "worker-frame",
    });

    render(() => (
      <InvocationRenderingSlot
        client={client}
        sessionId="parent"
        assistantMessageId="parent-assistant"
        toolCallId="task-call"
        mirrorHolderSessionId="child"
      />
    ));

    expect(screen.getByTestId("live-preview-pane")).toBeTruthy();
    await waitFor(() => expect(client.listSessionArtifacts).not.toHaveBeenCalled());
  });

  it("starts watching an attached live page before any frame arrives and skips hidden areas", () => {
    const observers: Array<{
      element: Element;
      notify: (visible: boolean) => void;
    }> = [];
    vi.stubGlobal("IntersectionObserver", class {
      private readonly cb: (entries: { isIntersecting: boolean }[]) => void;
      constructor(cb: (entries: { isIntersecting: boolean }[]) => void) {
        this.cb = cb;
      }
      observe = (element: Element) => {
        observers.push({
          element,
          notify: (visible) => this.cb([{ isIntersecting: visible }]),
        });
      };
      disconnect = vi.fn();
    });
    onTestFinished(() => { vi.unstubAllGlobals(); });

    const watchPreview = vi.fn(async (
      sessionId: string,
      req: { watching: boolean; page_id: string },
    ) => {
      if (req.watching) {
        const callId = req.page_id === "page-visible" ? "call-visible" : "call-hidden";
        const msgId = req.page_id === "page-visible" ? "assistant-visible" : "assistant-hidden";
        applyPreviewEvent({
          op: "frame",
          session_id: sessionId,
          page_id: req.page_id,
          assistant_message_id: msgId,
          tool_call_id: callId,
          seq: 2,
          title: `Title for ${req.page_id}`,
          jpeg_b64: `frame-${req.page_id}`,
        });
      }
      return req;
    });
    const client = stubClient({
      watchPreview,
      listSessionArtifacts: vi.fn(async () => ({ artifacts: [] })),
    });

    applyPreviewEvent({
      op: "attach",
      session_id: "sess",
      page_id: "page-visible",
      assistant_message_id: "assistant-visible",
      tool_call_id: "call-visible",
      seq: 1,
      title: "Visible page",
    });
    applyPreviewEvent({
      op: "attach",
      session_id: "sess",
      page_id: "page-hidden",
      assistant_message_id: "assistant-hidden",
      tool_call_id: "call-hidden",
      seq: 1,
      title: "Hidden page",
    });

    render(() => (
      <>
        <InvocationRenderingSlot
          client={client}
          sessionId="sess"
          assistantMessageId="assistant-visible"
          toolCallId="call-visible"
        />
        <InvocationRenderingSlot
          client={client}
          sessionId="sess"
          assistantMessageId="assistant-hidden"
          toolCallId="call-hidden"
        />
      </>
    ));

    expect(screen.getAllByTestId("live-preview-pane")).toHaveLength(2);
    expect(watchPreview).not.toHaveBeenCalled();

    const visibleObserver = observers.find(
      (entry) => entry.element.getAttribute("data-page-id") === "page-visible",
    );
    const hiddenObserver = observers.find(
      (entry) => entry.element.getAttribute("data-page-id") === "page-hidden",
    );
    expect(visibleObserver).toBeTruthy();
    expect(hiddenObserver).toBeTruthy();

    hiddenObserver!.notify(false);
    flush();
    expect(watchPreview).not.toHaveBeenCalled();
    expect(screen.queryByAltText("Title for page-hidden")).toBeNull();

    visibleObserver!.notify(true);
    flush();
    expect(watchPreview).toHaveBeenCalledExactlyOnceWith("sess", {
      watching: true,
      page_id: "page-visible",
    });
    const visibleImg = screen.getByAltText("Title for page-visible");
    expect(visibleImg.getAttribute("src")).toContain("frame-page-visible");
    expect(screen.queryByAltText("Title for page-hidden")).toBeNull();

    hiddenObserver!.notify(true);
    flush();
    expect(watchPreview).toHaveBeenNthCalledWith(2, "sess", {
      watching: true,
      page_id: "page-hidden",
    });
    const hiddenImg = screen.getByAltText("Title for page-hidden");
    expect(hiddenImg.getAttribute("src")).toContain("frame-page-hidden");
  });

  it("unmounts the preview slot if a live page detaches without producing a frame", () => {
    const client = clientWithArtifacts();
    applyPreviewEvent({
      op: "attach",
      session_id: "sess",
      page_id: "page-empty",
      assistant_message_id: "assistant-empty",
      tool_call_id: "call-empty",
      seq: 1,
      title: "Empty page",
    });

    render(() => (
      <InvocationRenderingSlot
        client={client}
        sessionId="sess"
        assistantMessageId="assistant-empty"
        toolCallId="call-empty"
      />
    ));

    expect(screen.getByTestId("live-preview-pane")).toBeTruthy();

    applyPreviewEvent({
      op: "detach",
      session_id: "sess",
      page_id: "page-empty",
      assistant_message_id: "assistant-empty",
      tool_call_id: "call-empty",
      seq: 2,
    });
    flush();

    expect(screen.queryByTestId("live-preview-pane")).toBeNull();
    expect(screen.queryByTestId("invocation-rendering-slot")).toBeNull();
  });

  it("keeps the preview watched across mirrored slots until the last mirror unmounts", async () => {
    const client = clientWithArtifacts();
    applyPreviewEvent({
      op: "frame",
      session_id: "sess",
      page_id: "page-mirror",
      assistant_message_id: "assistant-m",
      tool_call_id: "call-m",
      seq: 1,
      jpeg_b64: "mirror-frame",
    });

    const [showFirst, setShowFirst] = createSignal(true);
    const [showSecond, setShowSecond] = createSignal(true);
    render(() => (
      <>
        <Show when={showFirst()}>
          <InvocationRenderingSlot
            client={client}
            sessionId="sess"
            assistantMessageId="assistant-m"
            toolCallId="call-m"
          />
        </Show>
        <Show when={showSecond()}>
          <InvocationRenderingSlot
            client={client}
            sessionId="sess"
            assistantMessageId="assistant-m"
            toolCallId="call-m"
          />
        </Show>
      </>
    ));

    expect(screen.getAllByTestId("live-preview-pane")).toHaveLength(2);
    await waitFor(() =>
      expect(client.watchPreview).toHaveBeenCalledExactlyOnceWith("sess", {
        watching: true,
        page_id: "page-mirror",
      }),
    );

    setShowFirst(false);
    flush();
    expect(screen.getAllByTestId("live-preview-pane")).toHaveLength(1);
    expect(client.watchPreview).toHaveBeenCalledTimes(1);

    setShowSecond(false);
    flush();
    await waitFor(() =>
      expect(client.watchPreview).toHaveBeenLastCalledWith("sess", {
        watching: false,
        page_id: "page-mirror",
      }),
    );
  });
});
