// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, expect, it, vi } from "vitest";
import type { EditorView } from "@codemirror/view";
import type { ProjectFileDocumentSession } from "../components/project-files-view-props.ts";
import { filesControllerFixture } from "../../test/files-controller-fixture.ts";
import { bindFilesEditorSurface } from "./files-editor-surface.ts";
import { bindFindableView } from "../../find/use-findable-view.ts";
import {
  cancelInlineEdit,
  finishInlineEdit,
  inlineEditDispatched,
  inlineEditOpen,
} from "../../components/source/inline-edit/inline-edit-controller.ts";
import { clearScopePreview } from "../../components/source/editor/codemirror-theme.ts";
import { getFilesEditorView } from "./files-editor-host.ts";
import { applyFilesBufferDraft } from "../documents/project-files-buffer-io.ts";
import { resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
vi.mock("../../find/use-findable-view.ts", () => ({ bindFindableView: vi.fn() }));
vi.mock("../../components/source/inline-edit/inline-edit-controller.ts", () => ({
  inlineEditOpen: vi.fn(),
  inlineEditDispatched: vi.fn(() => false),
  cancelInlineEdit: vi.fn(),
  finishInlineEdit: vi.fn(),
}));
vi.mock("../../components/source/editor/codemirror-theme.ts", async original => ({ ...await original<typeof import("../../components/source/editor/codemirror-theme.ts")>(), clearScopePreview: vi.fn() }));
vi.mock("./files-editor-host.ts", async original => ({ ...await original<typeof import("./files-editor-host.ts")>(), getFilesEditorView: vi.fn() }));
const disposers: Array<() => void> = [];
afterEach(() => { disposers.splice(0).forEach(dispose => dispose()); resetProjectFilesForTests(); vi.clearAllMocks(); });

it("publishes a file-window save session and retires it with the surface", async () => {
  const f = filesControllerFixture("editor-session"); const key = f.open();
  const onSessionChange = vi.fn(); const performSave = vi.fn().mockResolvedValue(true);
  const dispose = createRoot(stop => {
    bindFilesEditorSurface({ ...f.scope, projectId: f.projectId, editorPaneEl: () => undefined,
      document: () => ({ rootId: "root", path: " file.ts ", onSessionChange }), performSave }); return stop;
  }); disposers.push(dispose);
  flush();
  const session = onSessionChange.mock.calls[0]![0] as ProjectFileDocumentSession;
  expect(await session.save()).toBe(true); expect(performSave).not.toHaveBeenCalled();
  applyFilesBufferDraft(f.projectId, key, "draft");
  flush();
  expect(await session.save()).toBe(true);
  expect(performSave).toHaveBeenCalledWith(key);
  dispose(); expect(onSessionChange).toHaveBeenLastCalledWith(null);
});

it("clears inline preview on close and binds find to the presented buffer", () => {
  const f = filesControllerFixture("editor-find"); const key = f.open();
  const view = {} as EditorView; vi.mocked(getFilesEditorView).mockReturnValue(view);
  const [opened, setOpened] = createSignal<ReturnType<typeof inlineEditOpen>>(null);
  vi.mocked(inlineEditOpen).mockImplementation(opened);
  const pane = document.createElement("div");
  disposers.push(createRoot(dispose => {
    bindFilesEditorSurface({ ...f.scope, projectId: f.projectId, editorPaneEl: () => pane, document: () => undefined, performSave: vi.fn() }); return dispose;
  }));
  flush();
  const find = vi.mocked(bindFindableView).mock.calls[0]![0];
  expect(find.enabled?.()).toBe(true); expect(find.root()).toBe(pane); expect(find.getEditorView?.()).toBe(view);
  setOpened({ projectId: f.projectId, rootId: "root", path: "file.ts", bufferKey: key, mode: { kind: "inline" }, scope: { startLine: 1, endLine: 1, kind: "selection" }, anchor: { top: 0, left: 0, width: 10 } });
  flush();
  setOpened(null);
  flush();
  expect(clearScopePreview).toHaveBeenCalledWith(view); expect(getFilesEditorView).toHaveBeenCalledWith(f.projectId, key);
});

it("does not publish sessions for missing roots or blank document paths", () => {
  const f = filesControllerFixture("editor-missing"); const onSessionChange = vi.fn();
  disposers.push(createRoot(dispose => {
    bindFilesEditorSurface({ ...f.scope, projectId: f.projectId, editorPaneEl: () => undefined,
      document: () => ({ rootId: "missing", path: "file.ts", onSessionChange }), performSave: vi.fn() }); return dispose;
  }));
  expect(onSessionChange).not.toHaveBeenCalled();
  flush();
  const find = vi.mocked(bindFindableView).mock.calls[0]![0];
  expect(find.enabled?.()).toBe(false); expect(find.getEditorView?.()).toBeNull();
});

it("closes an open inline panel and clears its scope preview when switching active buffers", () => {
  const f = filesControllerFixture("editor-buffer-switch");
  const keyA = f.open("a.ts");
  const keyB = f.open("b.ts");
  const viewA = { id: "view-a" } as unknown as EditorView;
  vi.mocked(getFilesEditorView).mockImplementation((_pid, key) => (key === keyA ? viewA : undefined));
  const [opened, setOpened] = createSignal<ReturnType<typeof inlineEditOpen>>(null);
  vi.mocked(inlineEditOpen).mockImplementation(opened);
  const [activeKey, setActiveKey] = createSignal(keyA);
  disposers.push(createRoot(dispose => {
    bindFilesEditorSurface({
      ...f.scope,
      activeBuffer: () => f.scope.state().byKey[activeKey()] ?? null,
      projectId: f.projectId,
      editorPaneEl: () => undefined,
      document: () => undefined,
      performSave: vi.fn(),
    });
    return dispose;
  }));
  flush();

  // Another project's open panel is unaffected by buffer switches in this surface.
  setOpened({
    projectId: "other-project", rootId: "root", path: "a.ts", bufferKey: keyA,
    mode: { kind: "inline" }, scope: { startLine: 1, endLine: 1, kind: "selection" },
    anchor: { top: 0, left: 0, width: 10 },
  });
  setActiveKey(keyB);
  flush();
  expect(finishInlineEdit).not.toHaveBeenCalled();

  // Switching away before dispatch aborts the unsent request and closes the panel.
  setActiveKey(keyA);
  flush();
  vi.mocked(inlineEditDispatched).mockReturnValue(false);
  setOpened({
    projectId: f.projectId, rootId: "root", path: "a.ts", bufferKey: keyA,
    mode: { kind: "inline" }, scope: { startLine: 1, endLine: 1, kind: "selection" },
    anchor: { top: 0, left: 0, width: 10 },
  });
  flush();
  setActiveKey(keyB);
  flush();
  expect(clearScopePreview).toHaveBeenCalledWith(viewA);
  expect(cancelInlineEdit).toHaveBeenCalledOnce();
  expect(finishInlineEdit).not.toHaveBeenCalled();

  // Switching away after dispatch closes the panel without aborting so chat work continues.
  vi.mocked(cancelInlineEdit).mockClear();
  vi.mocked(finishInlineEdit).mockClear();
  setActiveKey(keyA);
  flush();
  vi.mocked(inlineEditDispatched).mockReturnValue(true);
  setOpened({
    projectId: f.projectId, rootId: "root", path: "a.ts", bufferKey: keyA,
    mode: { kind: "inline" }, scope: { startLine: 1, endLine: 1, kind: "selection" },
    anchor: { top: 0, left: 0, width: 10 },
  });
  flush();
  setActiveKey(keyB);
  flush();
  expect(finishInlineEdit).toHaveBeenCalledOnce();
  expect(cancelInlineEdit).not.toHaveBeenCalled();
});
