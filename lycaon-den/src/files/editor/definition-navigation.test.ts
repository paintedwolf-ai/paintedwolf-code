// @vitest-environment jsdom
import { EditorState } from "@codemirror/state";
import type { EditorView } from "@codemirror/view";
import { createRoot, createSignal, flush, onCleanup } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import { stubClient } from "../../test/client-fixture.ts";
import type { SourceDefinitionCandidate } from "../../api/types.ts";
import type { FileBuffer, ProjectFilesState } from "../documents/files-buffer-state.ts";
import { createDefinitionNavigation } from "./definition-navigation.ts";

const { openBuffer, pushJump, getView, markPending, clearPending, flushDraft } = vi.hoisted(() => ({
  flushDraft: vi.fn(async () => undefined),
  openBuffer: vi.fn(() => "destination"), pushJump: vi.fn(), getView: vi.fn(),
  markPending: vi.fn(), clearPending: vi.fn(),
}));
vi.mock("../documents/project-files-buffer-lifecycle.ts", () => ({ openFilesBuffer: openBuffer }));
vi.mock("../documents/editor-document.ts", () => ({ flushEditorDocumentDraft: flushDraft }));
vi.mock("../components/project-files-jump-bridge.ts", () => ({ pushProjectJump: pushJump }));
vi.mock("./files-editor-host.ts", () => ({ getFilesEditorView: getView }));
vi.mock("../../components/source/editor/codemirror-theme.ts", () => ({
  markSymbolPending: markPending, clearSymbolPending: clearPending,
}));
vi.mock("@codemirror/autocomplete", () => ({ closeCompletion: vi.fn() }));

type DefinitionResponse = { candidates: SourceDefinitionCandidate[]; truncated: boolean };
function deferred() {
  let resolve!: (result: DefinitionResponse) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<DefinitionResponse>((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}
const candidate = (path: string): SourceDefinitionCandidate => ({
  root_id: "root", path, line: 5, kind: "function", snippet: "function resolve() {}",
});
function navigation(request: LycaonClient["resolveProjectSourceDefinition"]) {
  return createRoot(dispose => {
    const subject = createDefinitionNavigation({
      projectId: () => "project", state: () => ({ activeKey: "source" }) as ProjectFilesState,
      activeBuffer: () => ({ key: "source", kind: "text", documentId: "document", rootId: "root", path: "source.ts" }) as FileBuffer,
      client: () => stubClient({ resolveProjectSourceDefinition: request }),
      sourceSessionId: () => "session", rootLabelFor: () => "Project root",
      cursor: () => ({ line: 2, col: 3 }),
    });
    onCleanup(subject.clearNoticeTimer);
    subject.observeKeyboardAndBuffer();
    return { ...subject, dispose };
  });
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.clearAllMocks();
  getView.mockReturnValue({ state: EditorState.create({ doc: "resolve()", selection: { anchor: 3 } }) } as EditorView);
});
afterEach(() => vi.useRealTimers());

describe("definition navigation request lifetime", () => {
  it("ignores an older result after a newer lookup navigates", async () => {
    const earlier = deferred();
    const later = deferred();
    const request = vi.fn().mockReturnValueOnce(earlier.promise).mockReturnValueOnce(later.promise);
    const subject = navigation(request);
    try {
      const first = subject.runGoToDefinition();
      await vi.waitFor(() => expect(request).toHaveBeenCalledTimes(1));
      const second = subject.runGoToDefinition();
      later.resolve({ candidates: [candidate("new.ts")], truncated: false });
      await second;
      earlier.resolve({ candidates: [candidate("old.ts")], truncated: false });
      await first;
      expect(openBuffer).toHaveBeenCalledTimes(1);
      expect(openBuffer).toHaveBeenCalledWith("project", expect.objectContaining({ path: "new.ts" }));
      expect(pushJump).toHaveBeenCalledTimes(2);
      expect(subject.definitionNotice()).toBeNull();
    } finally { subject.dispose(); }
  });

  it("Escape clears the pending mark and prevents a late result from navigating", async () => {
    const pending = deferred();
    const subject = navigation(vi.fn(() => pending.promise));
    try {
      const request = subject.runGoToDefinition();
      const escape = new KeyboardEvent("keydown", { key: "Escape", cancelable: true });
      window.dispatchEvent(escape);
      expect(escape.defaultPrevented).toBe(true);
      expect(clearPending).toHaveBeenCalledTimes(1);
      pending.resolve({ candidates: [candidate("late.ts")], truncated: false });
      await request;
      expect(openBuffer).not.toHaveBeenCalled();
      expect(subject.definitionPicker()).toBeNull();
      expect(subject.definitionNotice()).toBeNull();
    } finally { subject.dispose(); }
    const afterDispose = new KeyboardEvent("keydown", { key: "Escape", cancelable: true });
    window.dispatchEvent(afterDispose);
    expect(afterDispose.defaultPrevented).toBe(false);
    expect(vi.getTimerCount()).toBe(0);
  });

  it("cancels an in-flight lookup on disposal so late success cannot navigate or open picker", async () => {
    const pending = deferred();
    const lookup = vi.fn(() => pending.promise);
    const subject = navigation(lookup);
    const request = subject.runGoToDefinition();
    await vi.waitFor(() => expect(lookup).toHaveBeenCalledTimes(1));
    subject.dispose();
    expect(clearPending).toHaveBeenCalledTimes(1);

    pending.resolve({ candidates: [candidate("late-after-dispose.ts")], truncated: false });
    await request;

    expect(openBuffer).not.toHaveBeenCalled();
    expect(pushJump).not.toHaveBeenCalled();
    expect(subject.definitionPicker()).toBeNull();
    expect(subject.definitionNotice()).toBeNull();
    expect(vi.getTimerCount()).toBe(0);
  });

  it("cancels an in-flight lookup on disposal so late failure does not schedule a notice timer", async () => {
    const pending = deferred();
    const lookup = vi.fn(() => pending.promise);
    const subject = navigation(lookup);
    const request = subject.runGoToDefinition();
    await vi.waitFor(() => expect(lookup).toHaveBeenCalledTimes(1));
    subject.dispose();
    expect(clearPending).toHaveBeenCalledTimes(1);

    pending.reject(new Error("network lost"));
    await request;

    expect(subject.definitionNotice()).toBeNull();
    expect(vi.getTimerCount()).toBe(0);
  });

  it("scoping disposal cleanup to the owning observer leaves a newer observer's lookup intact", async () => {
    const secondPending = deferred();
    const request = vi.fn(() => secondPending.promise);
    const outer = createRoot((disposeOuter) => {
      const subject = createDefinitionNavigation({
        projectId: () => "project", state: () => ({ activeKey: "source" }) as ProjectFilesState,
        activeBuffer: () => ({ key: "source", kind: "text", rootId: "root", path: "source.ts" }) as FileBuffer,
        client: () => stubClient({ resolveProjectSourceDefinition: request }),
        sourceSessionId: () => "session", rootLabelFor: () => "Project root",
        cursor: () => ({ line: 2, col: 3 }),
      });
      onCleanup(subject.clearNoticeTimer);
      return { subject, disposeOuter };
    });

    const disposeFirst = createRoot((d) => {
      outer.subject.observeKeyboardAndBuffer();
      return d;
    });
    const disposeSecond = createRoot((d) => {
      outer.subject.observeKeyboardAndBuffer();
      return d;
    });
    try {
      const lookup = outer.subject.runGoToDefinition();
      // Disposing the superseded first observer must NOT cancel the second observer's lookup.
      disposeFirst();
      secondPending.resolve({ candidates: [candidate("live-observer.ts")], truncated: false });
      await lookup;
      expect(openBuffer).toHaveBeenCalledTimes(1);
      expect(openBuffer).toHaveBeenCalledWith("project", expect.objectContaining({ path: "live-observer.ts" }));
    } finally {
      disposeSecond();
      outer.disposeOuter();
    }
  });

  it("cancels an in-flight lookup when switching projects even if activeKey matches", async () => {
    const pending = deferred();
    const request = vi.fn(() => pending.promise);
    const [projectId, setProjectId] = createSignal("project-a");
    const subject = createRoot((dispose) => {
      const nav = createDefinitionNavigation({
        projectId,
        state: () => ({ activeKey: "source" }) as ProjectFilesState,
        activeBuffer: () => ({ key: "source", kind: "text", rootId: "root", path: "source.ts" }) as FileBuffer,
        client: () => stubClient({ resolveProjectSourceDefinition: request }),
        sourceSessionId: () => "session",
        rootLabelFor: () => "Project root",
        cursor: () => ({ line: 2, col: 3 }),
      });
      onCleanup(nav.clearNoticeTimer);
      nav.observeKeyboardAndBuffer();
      return { ...nav, dispose };
    });
    try {
      flush();
      const lookup = subject.runGoToDefinition();
      setProjectId("project-b");
      flush();
      expect(clearPending).toHaveBeenCalledTimes(1);

      pending.resolve({ candidates: [candidate("wrong-project.ts")], truncated: false });
      await lookup;
      expect(openBuffer).not.toHaveBeenCalled();
      expect(pushJump).not.toHaveBeenCalled();
      expect(subject.definitionPicker()).toBeNull();
    } finally {
      subject.dispose();
    }
  });
});

describe("definition question", () => {
  it("names the place of the word once the host holds what was typed", async () => {
    const line = "const \u{1F6D2} = other(resolve());";
    getView.mockReturnValue({ state: EditorState.create({
      doc: `resolve\n${line}`, selection: { anchor: 8 + line.indexOf("resolve") + 3 },
    }) } as EditorView);
    let delivered!: () => void;
    flushDraft.mockReturnValueOnce(new Promise<undefined>((yes) => { delivered = () => yes(undefined); }));
    const request = vi.fn(async () => ({ candidates: [], truncated: false }));
    const subject = navigation(request);
    try {
      const asked = subject.runGoToDefinition();
      expect(flushDraft).toHaveBeenCalledWith("document");
      expect(request).not.toHaveBeenCalled();
      delivered();
      await asked;
      expect(request).toHaveBeenCalledWith("project", {
        root_id: "root", path: "source.ts", symbol: "resolve", line: 2, column: line.indexOf("resolve") + 1,
      }, "session");
    } finally { subject.dispose(); }
  });
});

describe("definition jump history", () => {
  it("records the origin before opening the destination, then the destination", async () => {
    const subject = navigation(vi.fn(async () => ({ candidates: [candidate("target.ts")], truncated: false })));
    try {
      await subject.runGoToDefinition();
      expect(pushJump).toHaveBeenCalledTimes(2);
      const [origin, destination] = pushJump.mock.invocationCallOrder;
      const opened = openBuffer.mock.invocationCallOrder[0]!;
      expect(origin).toBeLessThan(opened);
      // Jump back from the destination returns to the origin, so the destination sits at the stack tip.
      expect(destination).toBeGreaterThan(opened);
    } finally { subject.dispose(); }
  });

  it("keeps a miss in the editor: a notice and no navigation", async () => {
    const subject = navigation(vi.fn(async () => ({ candidates: [], truncated: false })));
    try {
      await subject.runGoToDefinition();
      expect(subject.definitionNotice()).not.toBeNull();
      expect(openBuffer).not.toHaveBeenCalled();
      expect(pushJump).not.toHaveBeenCalled();
    } finally { subject.dispose(); }
  });
});
