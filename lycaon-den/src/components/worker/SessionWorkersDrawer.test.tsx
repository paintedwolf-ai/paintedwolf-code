import { render } from "@solidjs/testing-library";
import { createSignal, getOwner } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { refreshSessionWorkers } from "../../chat/actions/board-actions.ts";
import { flushWorkerTranscriptCoalesce } from "../../chat/worker/worker-transcript-coalesce.ts";
import { SessionWorkersDrawer } from "./SessionWorkersDrawer.tsx";

vi.mock("../../platform/connection/app-connection.ts", () => ({ getLycaonClient: vi.fn() }));
vi.mock("../../chat/actions/board-actions.ts", () => ({ refreshSessionWorkers: vi.fn(async () => {}) }));
vi.mock("../../chat/worker/worker-transcript-coalesce.ts", () => ({ flushWorkerTranscriptCoalesce: vi.fn() }));
vi.mock("./WorkersDrawer.tsx", () => ({ WorkersDrawer: () => null }));

const worker = {
  id: "job", parent_session_id: "session", child_session_id: "child",
  label: "implementer",
  agent_type: "implementer", status: "running" as const, created_at: "2026-01-01T00:00:00Z",
};

function mountDrawer(initialOpen: boolean) {
  const appStore = createAppStore();
  appStore.actions.setWorkers([worker]);
  const [open, setOpen] = createSignal(initialOpen);
  const unownedReads: boolean[] = [];
  const props = {
    appStore, projects: [], projectDir: "/fixture", sessionId: "session",
    selectedId: worker.id, backgroundHydrate: true, onClose: () => {},
    get open() {
      // JSX logical expressions may allocate a memo in their generated getter.
      if (!getOwner()) unownedReads.push(true);
      return open();
    },
  };
  const view = render(() => <SessionWorkersDrawer {...props} />);
  return { ...view, appStore, setOpen, unownedReads };
}

beforeEach(() => {
  vi.mocked(refreshSessionWorkers).mockResolvedValue(undefined);
});

afterEach(() => {
  vi.useRealTimers();
  vi.clearAllMocks();
});

describe("worker drawer hydration lifetime", () => {
  it("flushes pending rows and waits for the roster before hydrating an opened drawer", async () => {
    vi.useFakeTimers();
    let refreshed!: () => void;
    vi.mocked(refreshSessionWorkers).mockImplementation(() => new Promise<void>((resolve) => { refreshed = resolve; }));
    const listSessionMessages = vi.fn(async () => ({ messages: [], watermark: 0 }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ listSessionMessages }));
    const view = mountDrawer(false);
    vi.mocked(flushWorkerTranscriptCoalesce).mockClear();
    view.setOpen(true);
    await vi.advanceTimersByTimeAsync(250);
    expect(flushWorkerTranscriptCoalesce).toHaveBeenCalled();
    expect(refreshSessionWorkers).toHaveBeenCalledOnce();
    expect(vi.mocked(flushWorkerTranscriptCoalesce).mock.invocationCallOrder[0])
      .toBeLessThan(vi.mocked(refreshSessionWorkers).mock.invocationCallOrder[0]!);
    expect(listSessionMessages).not.toHaveBeenCalled();
    refreshed();
    await vi.advanceTimersByTimeAsync(0);
    expect(listSessionMessages).toHaveBeenCalledOnce();
    view.unmount();
  });

  it("retains reactive prop lifetimes across background hydration, opening and retries", async () => {
    vi.useFakeTimers();
    const listSessionMessages = vi.fn(async () => ({ messages: [], watermark: 0 }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ listSessionMessages }));
    const view = mountDrawer(false);
    await vi.advanceTimersByTimeAsync(250);
    expect(listSessionMessages).toHaveBeenCalled();
    view.setOpen(true);
    await vi.advanceTimersByTimeAsync(4000);
    expect(listSessionMessages.mock.calls.length).toBeGreaterThan(2);
    view.setOpen(false);
    await vi.advanceTimersByTimeAsync(250);
    expect(view.unownedReads).toEqual([]);
    view.unmount();
  });

  it.each([false, true])("retires pending hydration when removed and populates when mounted (open=%s)", async (open) => {
    vi.useFakeTimers();
    const nonemptyPage = {
      messages: [
        {
          id: "m-1",
          ord: 1,
          role: "assistant" as const,
          origin: "model" as const,
          authority: "none" as const,
          trust_tier: "trusted" as const,
          content: "Hydrated worker output",
          created_at: "2026-01-01T00:00:01Z",
        },
      ],
      watermark: 1,
    };

    // Unmounted negative control: late nonempty response must not install into the store.
    let releaseDisposed!: (value: typeof nonemptyPage) => void;
    const disposedFetch = vi.fn(() => new Promise<typeof nonemptyPage>((resolve) => {
      releaseDisposed = resolve;
    }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ listSessionMessages: disposedFetch }));
    const disposedView = mountDrawer(open);
    const installDisposed = vi.spyOn(disposedView.appStore.actions, "installWorkerTranscriptTail");
    await vi.advanceTimersByTimeAsync(250);
    expect(disposedFetch).toHaveBeenCalledOnce();
    disposedView.unmount();
    releaseDisposed(nonemptyPage);
    await vi.advanceTimersByTimeAsync(5000);
    expect(disposedFetch).toHaveBeenCalledOnce();
    expect(installDisposed).not.toHaveBeenCalled();
    expect(disposedView.appStore.state.workerTranscripts["child"]).toBeUndefined();
    expect(disposedView.unownedReads).toEqual([]);

    // Mounted positive control: the same nonempty response populates the real cache.
    let releaseMounted!: (value: typeof nonemptyPage) => void;
    const mountedFetch = vi.fn(() => new Promise<typeof nonemptyPage>((resolve) => {
      releaseMounted = resolve;
    }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ listSessionMessages: mountedFetch }));
    const mountedView = mountDrawer(open);
    const installMounted = vi.spyOn(mountedView.appStore.actions, "installWorkerTranscriptTail");
    await vi.advanceTimersByTimeAsync(250);
    expect(mountedFetch).toHaveBeenCalledOnce();
    releaseMounted(nonemptyPage);
    await vi.advanceTimersByTimeAsync(0);
    expect(installMounted).toHaveBeenCalledOnce();
    expect(mountedView.appStore.state.workerTranscripts["child"]?.window.tail.map((m) => m.id)).toEqual(["m-1"]);
    mountedView.unmount();
  });
});
