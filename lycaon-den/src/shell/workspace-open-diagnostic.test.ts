// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { beforeEach, describe, expect, it, vi } from "vitest";

const capture = vi.hoisted(() => ({
  enabled: true,
  record: vi.fn<(event: string, detail: Record<string, unknown>) => void>(),
}));

vi.mock("../chat/stream/den-main-thread-perf.ts", () => ({
  isPerfCaptureEnabled: () => capture.enabled,
  recordPerfDiagnostic: capture.record,
}));

import { traceWorkspaceOpening } from "./workspace-open-diagnostic.ts";

describe("workspace opening trace", () => {
  beforeEach(() => {
    capture.enabled = true;
    capture.record.mockClear();
  });

  it("records each change in what the veil waits on, then its reveal once", () => {
    const [workspaceKey, setWorkspaceKey] = createSignal("project:p1");
    const [pending, setPending] = createSignal<readonly string[]>(["session-list", "project/files-stage/tree"]);
    const [revealed, setRevealed] = createSignal(false);
    const dispose = createRoot((dispose) => {
      traceWorkspaceOpening(workspaceKey, pending, revealed);
      return dispose;
    });
    flush(() => setPending(["session-list", "project/files-stage/tree"]));
    flush(() => setPending(["paint"]));
    flush(() => setRevealed(true));
    flush(() => setPending(["chat-hydration"]));
    flush(() => setRevealed(false));
    flush(() => setRevealed(true));

    expect(capture.record.mock.calls.map(([event, detail]) => [event, detail.pending])).toEqual([
      ["workspace-opening-waiting", "session-list,project/files-stage/tree"],
      ["workspace-opening-waiting", "paint"],
      ["workspace-opening-revealed", undefined],
    ]);
    expect(capture.record.mock.calls[0]?.[1]).toMatchObject({
      key: "project:p1",
      visibility: document.visibilityState,
      focused: document.hasFocus(),
    });
    capture.record.mockClear();
    flush(() => {
      setWorkspaceKey("project:p2");
      setRevealed(false);
      setPending(["paint"]);
    });
    flush(() => setRevealed(true));
    expect(capture.record.mock.calls.map(([event, detail]) => [event, detail.key, detail.pending])).toEqual([
      ["workspace-opening-waiting", "project:p2", "paint"],
      ["workspace-opening-revealed", "project:p2", undefined],
    ]);
    dispose();
  });

  it("records nothing while capture is off", () => createRoot((dispose) => {
    capture.enabled = false;
    traceWorkspaceOpening(() => "project:p1", () => ["paint"], () => false);
    expect(capture.record).not.toHaveBeenCalled();
    dispose();
  }));
});
