import { stubClient } from "../../test/client-fixture.ts";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { describe, expect, it, onTestFinished, vi } from "vitest";
import { flush } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import {
  applyPreviewEvent,
  getPreviewForInvocation,
  resetLivePreviewStoreForTests,
} from "../../chat/visual/preview-store.ts";
import { LivePreviewPane } from "./LivePreviewPane.tsx";

function mockClient(): LycaonClient {
  return stubClient({
    watchPreview: vi.fn(async (
      _sessionId: string,
      req: { watching: boolean; page_id: string },
    ) => req),
  });
}

function apply(op: "attach" | "frame" | "action" | "detach", seq: number): void {
  applyPreviewEvent({
    op,
    session_id: "sess",
    page_id: "page-1",
    assistant_message_id: "assistant-1",
    tool_call_id: "call-1",
    seq,
    title: "Demo",
    jpeg_b64: op === "frame" ? "/9j/4AAQ" : undefined,
    action: op === "action"
      ? { label: "click · #go", target: "#go", x: 4, y: 8, w: 20, h: 10 }
      : undefined,
  });
}

describe("LivePreviewPane", () => {
  it("paints an invocation frame, overlays actions, and never forwards clicks", () => {
    resetLivePreviewStoreForTests();
    const client = mockClient();
    apply("attach", 1);
    apply("frame", 2);
    apply("action", 3);

    render(() => (
      <LivePreviewPane
        sessionId="sess"
        client={client}
        snapshot={() => getPreviewForInvocation("sess", "assistant-1", "call-1")}
      />
    ));

    expect(screen.getByTestId("live-preview-status").getAttribute("data-status")).toMatch(/live|busy/);
    expect(screen.getByTestId("live-preview-action").textContent).toContain("click");
    expect(fireEvent.click(screen.getByTestId("live-preview-stage"))).toBe(false);
    expect(client.watchPreview).toHaveBeenCalledTimes(1);
  });

  it("releases the host watch offscreen and disconnects observation on unmount", async () => {
    resetLivePreviewStoreForTests();
    const client = mockClient();
    const observe = vi.fn();
    const disconnect = vi.fn();
    let reportVisibility!: (visible: boolean) => void;
    vi.stubGlobal("IntersectionObserver", class {
      observe = observe;
      disconnect = disconnect;
      constructor(notify: (entries: { isIntersecting: boolean }[]) => void) {
        reportVisibility = visible => notify([{ isIntersecting: visible }]);
      }
    });
    onTestFinished(() => { vi.unstubAllGlobals(); });
    apply("attach", 1);
    apply("frame", 2);
    const view = render(() => (
      <LivePreviewPane sessionId="sess" client={client}
        snapshot={() => getPreviewForInvocation("sess", "assistant-1", "call-1")} />
    ));
    expect(observe).toHaveBeenCalledExactlyOnceWith(screen.getByTestId("live-preview-pane"));
    expect(client.watchPreview).not.toHaveBeenCalled();

    reportVisibility(false);
    flush();
    expect(client.watchPreview).not.toHaveBeenCalled();

    reportVisibility(true);
    flush();
    expect(client.watchPreview).toHaveBeenNthCalledWith(1, "sess", { page_id: "page-1", watching: true });

    reportVisibility(false);
    flush();
    await vi.waitFor(() =>
      expect(client.watchPreview).toHaveBeenNthCalledWith(2, "sess", { page_id: "page-1", watching: false }),
    );
    expect(screen.getByAltText("Demo")).toBeTruthy();

    reportVisibility(true);
    flush();
    await vi.waitFor(() =>
      expect(client.watchPreview).toHaveBeenNthCalledWith(3, "sess", { page_id: "page-1", watching: true }),
    );
    apply("action", 3);
    flush();
    expect(client.watchPreview).toHaveBeenCalledTimes(3);

    view.unmount();
    expect(disconnect).toHaveBeenCalledOnce();
    await vi.waitFor(() =>
      expect(client.watchPreview).toHaveBeenNthCalledWith(4, "sess", { page_id: "page-1", watching: false }),
    );
  });

  it("retains the final frame at the same invocation without reacquiring a watch", () => {
    resetLivePreviewStoreForTests();
    const client = mockClient();
    apply("attach", 1);
    apply("frame", 2);
    apply("detach", 3);

    render(() => (
      <LivePreviewPane
        sessionId="sess"
        client={client}
        snapshot={() => getPreviewForInvocation("sess", "assistant-1", "call-1")}
      />
    ));

    expect(screen.getByTestId("live-preview-status").getAttribute("data-status")).toBe("ended");
    expect(screen.getByTestId("live-preview-pane")).toBeTruthy();
    expect(screen.getByAltText("Demo")).toBeTruthy();
    expect(client.watchPreview).not.toHaveBeenCalled();
  });
});
