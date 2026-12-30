// @vitest-environment jsdom
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@solidjs/testing-library";
import { createFilesEditorMenus, FilesEditorContextMenus } from "./FilesEditorMenus.tsx";
import { openFilesBuffer, resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
import { projectFilesState } from "../documents/files-buffer-state.ts";

afterEach(() => {
  cleanup();
  resetProjectFilesForTests();
  vi.clearAllMocks();
});

describe("FilesEditorMenus buffer switch lifecycle", () => {
  it("closes open format menus when switching to another file so actions cannot hit the new file", () => {
    const projectId = "menu-switch-project";
    const keyA = openFilesBuffer(projectId, {
      rootId: "root",
      rootLabel: "Root",
      path: "a.ts",
      intent: "permanent",
    });
    const keyB = openFilesBuffer(projectId, {
      rootId: "root",
      rootLabel: "Root",
      path: "b.ts",
      intent: "permanent",
    });
    const [activeKey, setActiveKey] = createSignal(keyA);
    const activeBuffer = () => projectFilesState(projectId).byKey[activeKey()]!;
    const onChooseLineEndings = vi.fn();
    let menus!: ReturnType<typeof createFilesEditorMenus>;

    render(() => {
      menus = createFilesEditorMenus({
        projectId: () => projectId,
        buffer: activeBuffer,
        currentView: () => undefined,
        editable: () => true,
        roots: () => [
          {
            id: "root",
            label: "Root",
            path: "/repo",
            is_primary: true,
            added_at: "2026-01-01T00:00:00Z",
            kind: "attached",
          },
        ],
        version: () => null,
        activeReaderHandle: () => undefined,
        activeEditorView: () => undefined,
        lineFactsOpen: () => false,
        symbolMenuOpen: () => false,
        definitionPickerOpen: () => false,
        onInnerLayerChange: vi.fn(),
      });
      return (
        <FilesEditorContextMenus
          projectId={projectId}
          buffer={activeBuffer()}
          editable={true}
          version={null}
          versionComparison="current"
          onChooseLineEndings={onChooseLineEndings}
          menus={menus}
        />
      );
    });

    // Open indent menu on file A, then switch to file B.
    menus.setIndentMenu({ x: 10, y: 10 });
    flush();
    expect(screen.getByTestId("files-indent-spaces-2")).toBeTruthy();

    setActiveKey(keyB);
    flush();

    expect(screen.queryByTestId("files-indent-spaces-2")).toBeNull();
    expect(projectFilesState(projectId).byKey[keyB]!.indentOverride).toBeUndefined();

    // Open EOL menu on file B, then switch back to file A.
    menus.setEolMenu({ x: 10, y: 10 });
    flush();
    expect(screen.getByTestId("files-eol-crlf")).toBeTruthy();

    setActiveKey(keyA);
    flush();

    expect(screen.queryByTestId("files-eol-crlf")).toBeNull();
    expect(onChooseLineEndings).not.toHaveBeenCalled();
  });
});
