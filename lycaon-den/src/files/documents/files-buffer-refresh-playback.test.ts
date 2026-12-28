// @vitest-environment jsdom
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { createRoot } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { filesControllerFixture } from "../../test/files-controller-fixture.ts";
import { burstRemainingMs, consumeBurstMs } from "./buffer-typing.ts";
import { createBufferRefresh } from "./files-buffer-refresh.ts";
import { applyFilesBufferLoad } from "./project-files-buffer-io.ts";
import { resetProjectFilesForTests } from "./project-files-buffer-lifecycle.ts";
import { completeFilesEditorAttach, resetFilesEditorHostForTests } from "../editor/files-editor-host.ts";
import { hunkPlaybackExtension, PLAYBACK_BURST_BUDGET_MS } from "../walk/hunk-playback.ts";

const disposers: Array<() => void> = [];

beforeEach(() => {
  vi.useFakeTimers();
  document.body.innerHTML = "";
  resetFilesEditorHostForTests();
  resetProjectFilesForTests();
});

afterEach(() => {
  disposers.splice(0).forEach((dispose) => dispose());
  vi.useRealTimers();
  document.body.innerHTML = "";
  resetFilesEditorHostForTests();
  resetProjectFilesForTests();
  vi.clearAllMocks();
});

function sourceResponse(path: string, content: string, sha256: string) {
  return {
    file_id: "",
    version_id: "",
    workspace_id: "ws-1",
    workspace_kind: "project" as const,
    path,
    content,
    over_limit: false,
    writable: true,
    binary: false,
    size_bytes: content.length,
    sha256,
  };
}

describe("clean buffer refresh playback lifecycle and burst accounting", () => {
  it("accounts for real playback duration, cancels prior session on replacement without clearing successor lifetime, and cleans up on teardown", async () => {
    const f = filesControllerFixture("proj-refresh-playback");
    const key = f.open("src/live.ts");
    applyFilesBufferLoad(f.projectId, key, sourceResponse("src/live.ts", "v0\n", "sha-0"));

    const host = document.createElement("div");
    document.body.appendChild(host);
    const view = new EditorView({
      parent: host,
      state: EditorState.create({ doc: "v0\n", extensions: [hunkPlaybackExtension] }),
    });
    completeFilesEditorAttach({
      projectId: f.projectId,
      key,
      path: "src/live.ts",
      view,
      handlers: {},
      host,
    });
    disposers.push(() => {
      view.destroy();
      host.remove();
    });

    const getProjectSource = vi.fn()
      .mockResolvedValueOnce(sourceResponse("src/live.ts", "v0\nv1\n", "sha-1"))
      .mockResolvedValueOnce(sourceResponse("src/live.ts", "v0\nv1\nv2\n", "sha-2"))
      .mockResolvedValueOnce(sourceResponse("src/live.ts", "v0\nv1\nv2\nv3\n", "sha-3"));
    Object.assign(f.client, { getProjectSource });

    let disposeOwner!: () => void;
    const refresh = createRoot((dispose) => {
      disposeOwner = dispose;
      disposers.push(dispose);
      return createBufferRefresh({
        projectId: () => f.projectId,
        client: () => f.client,
        sourceSessionId: () => "session-1",
        state: f.state,
        dropFileVersionState: vi.fn(),
        loadVersionHistory: vi.fn(),
        setSaveError: vi.fn(),
        versionForBuffer: () => null,
        reloadFormatSettings: vi.fn(),
        flashUpdatedNote: vi.fn(),
        shouldApply: () => true,
      });
    });

    const flushMicrotasks = async () => {
      for (let i = 0; i < 6; i++) await Promise.resolve();
    };

    // First clean refresh settles document immediately and starts visual playback.
    refresh(f.state().byKey[key]!);
    await flushMicrotasks();
    expect(view.state.doc.toString()).toBe("v0\nv1\n");
    expect(view.dom.querySelector(".cm-den-hunk-add")).not.toBeNull();
    // Burst budget has not been prematurely consumed at synchronous settle.
    expect(burstRemainingMs(f.projectId, key, PLAYBACK_BURST_BUDGET_MS, PLAYBACK_BURST_BUDGET_MS))
      .toBe(PLAYBACK_BURST_BUDGET_MS);

    // Advance 120ms, then replace with a second refresh BEFORE the first finishes.
    await vi.advanceTimersByTimeAsync(120);
    refresh(f.state().byKey[key]!);
    await flushMicrotasks();
    expect(view.state.doc.toString()).toBe("v0\nv1\nv2\n");
    // Prior playback consumed 120ms on cancellation without overspending or clearing successor's decoration.
    const afterReplace = burstRemainingMs(f.projectId, key, PLAYBACK_BURST_BUDGET_MS, PLAYBACK_BURST_BUDGET_MS);
    expect(afterReplace).toBe(PLAYBACK_BURST_BUDGET_MS - 120);
    expect(view.dom.querySelector(".cm-den-hunk-add")).not.toBeNull();

    // Let successor complete its full insert fade (600ms).
    await vi.advanceTimersByTimeAsync(600);
    const afterSecond = burstRemainingMs(f.projectId, key, PLAYBACK_BURST_BUDGET_MS, PLAYBACK_BURST_BUDGET_MS);
    expect(afterSecond).toBe(PLAYBACK_BURST_BUDGET_MS - 120 - 600);
    expect(view.dom.querySelector(".cm-den-hunk-add")).toBeNull();

    // Start a third refresh and dispose the owner mid-playback: cancels playback timer and accounts elapsed time once.
    const timersBeforeThird = vi.getTimerCount();
    refresh(f.state().byKey[key]!);
    await flushMicrotasks();
    expect(view.state.doc.toString()).toBe("v0\nv1\nv2\nv3\n");
    await vi.advanceTimersByTimeAsync(80);
    disposeOwner();
    expect(view.dom.querySelector(".cm-den-hunk-add")).toBeNull();
    expect(vi.getTimerCount()).toBeLessThanOrEqual(timersBeforeThird);
    expect(burstRemainingMs(f.projectId, key, PLAYBACK_BURST_BUDGET_MS, PLAYBACK_BURST_BUDGET_MS))
      .toBe(PLAYBACK_BURST_BUDGET_MS - 120 - 600 - 80);
  });

  it("charges prior playback before reading successor remainder on a nearly exhausted burst and keeps idle reset separate", async () => {
    const f = filesControllerFixture("proj-refresh-nearly-exhausted");
    const key = f.open("src/tight.ts");
    applyFilesBufferLoad(f.projectId, key, sourceResponse("src/tight.ts", "v0\n", "sha-0"));

    const host = document.createElement("div");
    document.body.appendChild(host);
    const view = new EditorView({
      parent: host,
      state: EditorState.create({ doc: "v0\n", extensions: [hunkPlaybackExtension] }),
    });
    completeFilesEditorAttach({
      projectId: f.projectId,
      key,
      path: "src/tight.ts",
      view,
      handlers: {},
      host,
    });
    disposers.push(() => {
      view.destroy();
      host.remove();
    });

    const getProjectSource = vi.fn()
      .mockResolvedValueOnce(sourceResponse("src/tight.ts", "v0\nv1\n", "sha-1"))
      .mockResolvedValueOnce(sourceResponse("src/tight.ts", "v0\nv1\nv2\n", "sha-2"))
      .mockResolvedValueOnce(sourceResponse("src/tight.ts", "v0\nv1\nv2\nv3\n", "sha-3"));
    Object.assign(f.client, { getProjectSource });

    const refresh = createRoot((dispose) => {
      disposers.push(dispose);
      return createBufferRefresh({
        projectId: () => f.projectId,
        client: () => f.client,
        sourceSessionId: () => "session-1",
        state: f.state,
        dropFileVersionState: vi.fn(),
        loadVersionHistory: vi.fn(),
        setSaveError: vi.fn(),
        versionForBuffer: () => null,
        reloadFormatSettings: vi.fn(),
        flashUpdatedNote: vi.fn(),
        shouldApply: () => true,
      });
    });

    const flushMicrotasks = async () => {
      for (let i = 0; i < 6; i++) await Promise.resolve();
    };

    // Pre-consume 1800ms of the 2000ms burst, leaving 200ms.
    consumeBurstMs(f.projectId, key, 1800, PLAYBACK_BURST_BUDGET_MS);
    expect(burstRemainingMs(f.projectId, key, PLAYBACK_BURST_BUDGET_MS, PLAYBACK_BURST_BUDGET_MS)).toBe(200);

    // First refresh starts with 200ms remaining; replace after 150ms before it settles.
    refresh(f.state().byKey[key]!);
    await flushMicrotasks();
    expect(view.dom.querySelector(".cm-den-hunk-add")).not.toBeNull();

    await vi.advanceTimersByTimeAsync(150);
    refresh(f.state().byKey[key]!);
    await flushMicrotasks();
    expect(view.state.doc.toString()).toBe("v0\nv1\nv2\n");

    // Prior 150ms was charged once before successor read remaining (200 - 150 = 50ms);
    // first session's late completion microtask did not charge twice.
    expect(burstRemainingMs(f.projectId, key, PLAYBACK_BURST_BUDGET_MS, PLAYBACK_BURST_BUDGET_MS)).toBe(50);

    // Successor only receives the post-charge 50ms remainder (still visible at 49ms, cleared at 50ms).
    await vi.advanceTimersByTimeAsync(49);
    expect(view.dom.querySelector(".cm-den-hunk-add")).not.toBeNull();
    await vi.advanceTimersByTimeAsync(1);
    await flushMicrotasks();
    expect(view.dom.querySelector(".cm-den-hunk-add")).toBeNull();
    expect(burstRemainingMs(f.projectId, key, PLAYBACK_BURST_BUDGET_MS, PLAYBACK_BURST_BUDGET_MS)).toBe(0);

    // Separate idle reset: staying idle longer than the burst window restores full budget.
    await vi.advanceTimersByTimeAsync(PLAYBACK_BURST_BUDGET_MS + 1);
    expect(burstRemainingMs(f.projectId, key, PLAYBACK_BURST_BUDGET_MS, PLAYBACK_BURST_BUDGET_MS))
      .toBe(PLAYBACK_BURST_BUDGET_MS);

    refresh(f.state().byKey[key]!);
    await flushMicrotasks();
    expect(view.state.doc.toString()).toBe("v0\nv1\nv2\nv3\n");
    expect(view.dom.querySelector(".cm-den-hunk-add")).not.toBeNull();
  });

  it("clears stale playback decoration when a replacement refresh takes an early-return route", async () => {
    const f = filesControllerFixture("proj-refresh-early-return");
    const key = f.open("src/early.ts");
    applyFilesBufferLoad(f.projectId, key, sourceResponse("src/early.ts", "v0\n", "sha-0"));

    const host = document.createElement("div");
    document.body.appendChild(host);
    const view = new EditorView({
      parent: host,
      state: EditorState.create({ doc: "v0\n", extensions: [hunkPlaybackExtension] }),
    });
    completeFilesEditorAttach({
      projectId: f.projectId,
      key,
      path: "src/early.ts",
      view,
      handlers: {},
      host,
    });
    disposers.push(() => {
      view.destroy();
      host.remove();
    });

    const getProjectSource = vi.fn()
      .mockResolvedValueOnce(sourceResponse("src/early.ts", "v0\nv1\n", "sha-1"))
      // Second response has identical text (hits early return in applyCleanDiskContent).
      .mockResolvedValueOnce(sourceResponse("src/early.ts", "v0\nv1\n", "sha-1b"));
    Object.assign(f.client, { getProjectSource });

    const refresh = createRoot((dispose) => {
      disposers.push(dispose);
      return createBufferRefresh({
        projectId: () => f.projectId,
        client: () => f.client,
        sourceSessionId: () => "session-1",
        state: f.state,
        dropFileVersionState: vi.fn(),
        loadVersionHistory: vi.fn(),
        setSaveError: vi.fn(),
        versionForBuffer: () => null,
        reloadFormatSettings: vi.fn(),
        flashUpdatedNote: vi.fn(),
        shouldApply: () => true,
      });
    });

    const flushMicrotasks = async () => {
      for (let i = 0; i < 6; i++) await Promise.resolve();
    };

    refresh(f.state().byKey[key]!);
    await flushMicrotasks();
    expect(view.dom.querySelector(".cm-den-hunk-add")).not.toBeNull();

    await vi.advanceTimersByTimeAsync(90);
    refresh(f.state().byKey[key]!);
    await flushMicrotasks();

    // Early-return replacement cancels the active playback, removes stale decoration, and charges 90ms once.
    expect(view.dom.querySelector(".cm-den-hunk-add")).toBeNull();
    expect(burstRemainingMs(f.projectId, key, PLAYBACK_BURST_BUDGET_MS, PLAYBACK_BURST_BUDGET_MS))
      .toBe(PLAYBACK_BURST_BUDGET_MS - 90);
  });
});
