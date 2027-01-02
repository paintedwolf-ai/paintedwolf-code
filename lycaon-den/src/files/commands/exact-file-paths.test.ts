// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { GitDiffStatItem, SourceChange } from "../../api/types.ts";
import { seedStockFrame } from "../../contributions/stock-frame-test.ts";
import { resetContributionStoreForTest } from "../../contributions/contribution-store.ts";
import { resetDispatcherForTests } from "../../shortcuts/dispatcher.ts";
import type { ContextMenuItem } from "../../components/ContextMenu.tsx";
import {
  filesContextMenuItems,
  resolveFilesContextTarget,
  type FilesContextMenuActions,
} from "./project-files-context-menu.ts";
import { trashConfirmBody } from "./project-files-lifecycle.ts";
import { fileBufferKey } from "../components/project-files-model.ts";
import {
  applyBufferSourceChanged,
  setBufferLiveHandlers,
} from "../documents/buffer-live.ts";
import { applyFilesBufferDraft, applyFilesBufferLoad } from "../documents/project-files-buffer-io.ts";
import {
  openFilesBuffer,
  resetProjectFilesForTests,
} from "../documents/project-files-buffer-lifecycle.ts";
import { projectFilesState } from "../documents/files-buffer-state.ts";
import {
  activityFileOpenTarget,
  gitChangeOpenTarget,
  gitDiffSideOpenTarget,
} from "../source/file-open-target.ts";
import {
  loadClosedBufferRingStore,
  parseClosedBufferRing,
} from "../tabs/closed-buffer-ring.ts";

const TRICKY_NAMES = [
  " z",
  "z ",
  " ",
  "a\\b",
  "@foo",
] as const;

const NEIGHBOR = "z";
const PROJECT = "exact-paths-project";
const ROOT_ID = "r1";
const ROOT_PATH = "/Users/me/repo";

function flattenMenu(items: readonly ContextMenuItem[]): ContextMenuItem[] {
  return items.flatMap((item) => [
    item,
    ...(item.submenu ? flattenMenu(item.submenu) : []),
  ]);
}

function makeActions() {
  const actions: FilesContextMenuActions = {
    newFile: vi.fn(),
    newFolder: vi.fn(),
    rename: vi.fn(),
    moveTo: vi.fn(),
    duplicate: vi.fn(),
    moveToTrash: vi.fn(),
    copyPath: vi.fn(),
    copyRelativePath: vi.fn(),
    addToChat: vi.fn(),
    openFile: vi.fn(),
    openFileInNewWindow: vi.fn(),
    openInTarget: (t) =>
      t.surface === "tree-row"
        ? { absolutePath: `${ROOT_PATH}/${t.path}`, projectRoots: [ROOT_PATH], entryKind: "file" }
        : null,
    collapseAllFolders: vi.fn(),
    expandAllFolders: vi.fn(),
    closeTab: vi.fn(),
    closeOtherTabs: vi.fn(),
    closeToTheRight: vi.fn(),
    closeSavedTabs: vi.fn(),
    closeAllTabs: vi.fn(),
    keepOpenTab: vi.fn(),
    tabIsPreview: vi.fn(() => false),
    togglePinTab: vi.fn(),
    tabIsPinned: vi.fn(() => false),
    openFilesList: vi.fn(),
    renameTab: vi.fn(),
    trashTab: vi.fn(),
    copyTabPath: vi.fn(),
    copyTabRelativePath: vi.fn(),
    addTabToChat: vi.fn(),
    copyPathLine: vi.fn(),
    copyRelativePathLine: vi.fn(),
    addPathLineToChat: vi.fn(),
    revealInTree: vi.fn(),
    tabRevealInTree: () => ({ onSelect: vi.fn() }),
    infoCopyPath: vi.fn(),
    infoCopyRelativePath: vi.fn(),
    infoAddToChat: vi.fn(),
    editorCopyPath: vi.fn(),
    editorCopyRelativePath: vi.fn(),
    editorAddSelectionToChat: vi.fn(),
    editorSelectionVerb: vi.fn(),
    editorSymbol: {
      target: { kind: "missing", reason: "whitespace" },
      rename: vi.fn(),
      goToDefinition: vi.fn(),
    },
    editorHasFinding: false,
  };
  return actions;
}

function openLoaded(path: string, content = "body") {
  const key = openFilesBuffer(PROJECT, {
    intent: "permanent",
    rootId: ROOT_ID,
    rootLabel: "repo",
    path,
  });
  applyFilesBufferLoad(PROJECT, key, {
    file_id: "",
    version_id: "",
    workspace_id: "ws-1",
    workspace_kind: "project",
    path,
    content,
    over_limit: false,
    writable: true,
    binary: false,
    size_bytes: content.length,
    sha256: `sha-${path}`,
  });
  return key;
}

function changeEvent(
  partial: Partial<SourceChange> & { op: SourceChange["op"]; path: string },
): SourceChange {
  return {
    root_id: ROOT_ID,
    origin: "agent",
    changed_at: new Date().toISOString(),
    ...partial,
  };
}

beforeEach(() => {
  seedStockFrame();
  resetProjectFilesForTests();
  setBufferLiveHandlers(PROJECT, null);
  loadClosedBufferRingStore(undefined);
  document.body.innerHTML = "";
});

afterEach(() => {
  resetDispatcherForTests();
  resetContributionStoreForTest();
  setBufferLiveHandlers(PROJECT, null);
  loadClosedBufferRingStore(undefined);
});

describe("exact file paths across Den", () => {
  describe.each(TRICKY_NAMES)("tricky name %j beside neighbor 'z'", (name) => {
    it("tree-row context menu actions act only on the selected row, never 'z' or '.'", () => {
      const row = document.createElement("div");
      row.setAttribute("data-files-ctx", "tree-row");
      row.dataset.root = ROOT_ID;
      row.dataset.path = name;
      row.dataset.name = name;
      row.dataset.isdir = "false";
      row.dataset.isroot = "false";
      document.body.appendChild(row);

      const resolved = resolveFilesContextTarget(row);
      expect(resolved).toMatchObject({
        surface: "tree-row",
        rootId: ROOT_ID,
        path: name,
        name,
        isDir: false,
        isRoot: false,
      });

      const actions = makeActions();
      const items = flattenMenu(filesContextMenuItems(resolved, actions) ?? []);
      const click = (testId: string) => {
        const item = items.find((i) => i.testId === testId);
        expect(item, `menu item ${testId} missing`).toBeDefined();
        item?.onSelect?.();
      };

      click("files-ctx-trash");
      expect(actions.moveToTrash).toHaveBeenCalledWith(ROOT_ID, name, name, false);
      expect(trashConfirmBody(name, false)).toContain(`"${name}"`);

      click("files-ctx-rename");
      expect(actions.rename).toHaveBeenCalledWith(ROOT_ID, name, false);

      click("files-ctx-move-to");
      expect(actions.moveTo).toHaveBeenCalledWith(ROOT_ID, name, false);

      click("files-ctx-open");
      expect(actions.openFile).toHaveBeenCalledWith(ROOT_ID, name);

      click("files-ctx-open-window");
      expect(actions.openFileInNewWindow).toHaveBeenCalledWith(ROOT_ID, name, name);

      click("files-ctx-duplicate");
      expect(actions.duplicate).toHaveBeenCalledWith(ROOT_ID, name, false);

      click("files-ctx-copy-path");
      expect(actions.copyPath).toHaveBeenCalledWith(ROOT_ID, name);

      click("files-ctx-copy-relative-path");
      expect(actions.copyRelativePath).toHaveBeenCalledWith(ROOT_ID, name);

      click("files-ctx-add-to-chat");
      expect(actions.addToChat).toHaveBeenCalledWith(ROOT_ID, name, false);
    });

    it("breadcrumb, tab, and changed-file context targets preserve the exact path", () => {
      const crumb = document.createElement("button");
      crumb.setAttribute("data-files-ctx", "breadcrumb");
      crumb.dataset.root = ROOT_ID;
      crumb.dataset.path = name;
      crumb.dataset.isdir = "false";
      document.body.appendChild(crumb);
      expect(resolveFilesContextTarget(crumb)).toEqual({
        surface: "breadcrumb",
        rootId: ROOT_ID,
        path: name,
        isDir: false,
      });

      const key = fileBufferKey(ROOT_ID, name);
      const tab = document.createElement("div");
      tab.setAttribute("data-files-ctx", "tab");
      tab.dataset.key = key;
      tab.dataset.root = ROOT_ID;
      tab.dataset.path = name;
      tab.dataset.name = name;
      document.body.appendChild(tab);
      expect(resolveFilesContextTarget(tab)).toEqual({
        surface: "tab",
        bufferKey: key,
        rootId: ROOT_ID,
        path: name,
        name,
      });

      const changed = document.createElement("div");
      changed.setAttribute("data-files-ctx", "changed-file");
      changed.dataset.rootId = ROOT_ID;
      changed.dataset.path = name;
      changed.dataset.name = name;
      document.body.appendChild(changed);
      expect(resolveFilesContextTarget(changed)).toEqual({
        surface: "changed-file",
        rootId: ROOT_ID,
        path: name,
        name,
      });
    });

    it("live delete, write, and rename events affect only the matching buffer, never neighbor 'z'", () => {
      const neighborKey = openLoaded(NEIGHBOR, "neighbor");
      openLoaded(name, "target");
      const onClean = vi.fn();
      const onDirty = vi.fn();
      const onForeignDeleteDirty = vi.fn();
      setBufferLiveHandlers(PROJECT, {
        onCleanDiskChange: onClean,
        onDirtyDiskChange: onDirty,
        onForeignDeleteDirty,
      });

      // Write event for tricky name notifies only target, never neighbor.
      applyBufferSourceChanged(
        PROJECT,
        "project",
        changeEvent({ op: "write", path: name }),
      );
      expect(onClean).toHaveBeenCalledTimes(1);
      expect(onClean.mock.calls[0]![0].path).toBe(name);

      // Rename event from tricky name retargets only target, never neighbor.
      applyBufferSourceChanged(
        PROJECT,
        "project",
        changeEvent({ op: "rename", from_path: name, path: "renamed-out" }),
      );
      expect(projectFilesState(PROJECT).byKey[neighborKey]?.path).toBe(NEIGHBOR);
      const renamedBuf = Object.values(projectFilesState(PROJECT).byKey).find(
        (b) => b.path === "renamed-out",
      );
      expect(renamedBuf).toBeDefined();

      // Rename back to tricky name preserves exact destination path.
      applyBufferSourceChanged(
        PROJECT,
        "project",
        changeEvent({ op: "rename", from_path: "renamed-out", path: name }),
      );
      expect(projectFilesState(PROJECT).byKey[neighborKey]?.path).toBe(NEIGHBOR);
      const restored = Object.values(projectFilesState(PROJECT).byKey).find(
        (b) => b.path === name,
      );
      expect(restored).toBeDefined();

      // Dirty delete event flags only target, never neighbor.
      applyFilesBufferDraft(PROJECT, restored!.key, "edited");
      applyBufferSourceChanged(
        PROJECT,
        "project",
        changeEvent({ op: "delete", path: name }),
      );
      expect(onForeignDeleteDirty).toHaveBeenCalledTimes(1);
      expect(onForeignDeleteDirty.mock.calls[0]![0].map((b: { path: string }) => b.path)).toEqual([name]);
      expect(onForeignDeleteDirty.mock.calls[0]![1].path).toBe(name);
      expect(projectFilesState(PROJECT).byKey[neighborKey]).toBeDefined();

      // Clean delete closes only target, leaving neighbor open.
      resetProjectFilesForTests();
      const cleanNeighbor = openLoaded(NEIGHBOR, "neighbor");
      const cleanTarget = openLoaded(name, "target");
      applyBufferSourceChanged(
        PROJECT,
        "project",
        changeEvent({ op: "delete", path: name }),
      );
      expect(projectFilesState(PROJECT).byKey[cleanTarget]).toBeUndefined();
      expect(projectFilesState(PROJECT).byKey[cleanNeighbor]?.path).toBe(NEIGHBOR);
    });

    it("comparisons, activity rows and the list of closed tabs keep the path", () => {
      expect(gitChangeOpenTarget({
        projectId: PROJECT,
        file: { root_id: ROOT_ID, path: name, root_relative_path: name },
      })?.path).toBe(name);
      const item: GitDiffStatItem = {
        root_id: ROOT_ID,
        path: name,
        root_relative_path: name,
        old_path: name,
        old_root_relative_path: name,
        before_blob_oid: "blob-before",
        after_blob_oid: "blob-after",
        insertions: 1,
        deletions: 0,
      };
      for (const side of ["before", "after"] as const) {
        expect(gitDiffSideOpenTarget({ projectId: PROJECT, stage: "staged", side, item })?.path).toBe(name);
      }
      expect(activityFileOpenTarget({ projectId: PROJECT, mode: "live", rootId: ROOT_ID, path: name })?.path).toBe(name);
      const ring = parseClosedBufferRing({
        byProject: { [PROJECT]: [{ key: fileBufferKey(ROOT_ID, name), rootId: ROOT_ID, path: name }] },
      });
      expect(ring?.byProject?.[PROJECT]?.[0]?.path).toBe(name);
    });
  });
});
