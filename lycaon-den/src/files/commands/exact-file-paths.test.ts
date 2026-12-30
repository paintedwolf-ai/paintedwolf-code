// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { GitDiffStatItem, SearchHit, SourceChange } from "../../api/types.ts";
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
import { fileBufferKey, formatDistinctFileName } from "../components/project-files-model.ts";
import { readBreadcrumbAddress, readFileRowAddress } from "../tree/file-row-address.ts";
import {
  displaySourcePath,
  exactAddressFromQualifiedWirePath,
  exactRootAddress,
  resolveExactProjectFile,
  resolveExactRootPath,
} from "../../api/project-path.ts";
import { openSearchHit } from "../../search/search-hit-open.ts";
import { chatRefForSearchHit } from "../../chat/composer/search-add-to-chat.ts";
import {
  projectUserMessageParts,
  transcriptChipTarget,
} from "../../chat/transcript/content/user-message-parts.ts";
import {
  onMarkdownProjectPathLinkClick,
  renderMarkdownProjectPathLink,
  renderProjectPathButton,
} from "../../chat/markdown/markdown-project-path-link.ts";
import {
  resolveSelectionProvenance,
  selectionAttachmentFilename,
} from "../../chat/composer/selection-provenance.ts";
import { briefingTargetIdentity } from "../components/file-briefing-target.ts";
import { walkStepIndexForFile } from "../walk/walk-model.ts";
import { resolveChatContentLanguage } from "../components/chat-content-pretty.ts";
import { applyOpenFilesSurfaceRequest } from "../../platform/navigation/open-files-surface.ts";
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
import { windowSubject } from "../../platform/windows/window-subject.ts";
import { searchHitDisplay } from "../../search/search-hit-display.ts";
import {
  openSourceLocation,
  registerOpenSourceProjectLookup,
  registerOpenSourceSink,
  resetOpenSourceForTests,
} from "../../platform/navigation/open-source.ts";
import { revealInFileManager } from "../../platform/files/reveal-in-file-manager.ts";
import { classifyDroppedItem } from "../../platform/files/file-drop.ts";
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
  resetOpenSourceForTests();
  loadClosedBufferRingStore(undefined);
  document.body.innerHTML = "";
});

afterEach(() => {
  resetDispatcherForTests();
  resetContributionStoreForTest();
  setBufferLiveHandlers(PROJECT, null);
  resetOpenSourceForTests();
  loadClosedBufferRingStore(undefined);
  window.history.replaceState({}, "", "/");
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

    it("git open targets, activity targets, window addresses, search hits, openSourceLocation, revealInFileManager, drops, and closed-tab ring preserve exact paths", async () => {
      expect(
        gitChangeOpenTarget({
          projectId: PROJECT,
          file: { root_id: ROOT_ID, path: name, root_relative_path: name },
        })?.path,
      ).toBe(name);

      const diffItem: GitDiffStatItem = {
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
      const afterTarget = gitDiffSideOpenTarget({
        projectId: PROJECT,
        stage: "staged",
        side: "after",
        item: diffItem,
      });
      expect(afterTarget?.kind).toBe("historical-diff");
      expect(afterTarget?.path).toBe(name);

      const beforeTarget = gitDiffSideOpenTarget({
        projectId: PROJECT,
        stage: "staged",
        side: "before",
        item: diffItem,
      });
      expect(beforeTarget?.path).toBe(name);

      const actTarget = activityFileOpenTarget({
        projectId: PROJECT,
        mode: "live",
        rootId: ROOT_ID,
        path: name,
      });
      expect(actTarget?.path).toBe(name);

      // Window address
      const params = new URLSearchParams({
        window_subject: "file",
        project_id: PROJECT,
        root_id: ROOT_ID,
        path: name,
        view_id: "v1",
      });
      window.history.replaceState({}, "", `/?${params.toString()}`);
      expect(windowSubject()).toEqual({
        kind: "file",
        projectId: PROJECT,
        rootId: ROOT_ID,
        path: name,
        viewId: "v1",
      });

      // Search hit: display + end-to-end openSearchHit + Add to chat (with and without root_id)
      const hit: SearchHit = {
        hit_id: "h1",
        hit_kind: "file",
        project_id: PROJECT,
        root_id: ROOT_ID,
        path: name,
        title: name,
        source: "file",
      };
      expect(searchHitDisplay(hit).openPath?.path).toBe(name);

      const searchRoots = [{ id: ROOT_ID, path: ROOT_PATH, is_primary: true, label: "repo" }];
      const sink = vi.fn();
      registerOpenSourceSink(sink);
      registerOpenSourceProjectLookup(() => ({ roots: searchRoots }));

      // openSearchHit with root_id
      openSearchHit(hit, vi.fn());
      await Promise.resolve();
      expect(sink).toHaveBeenLastCalledWith(
        expect.objectContaining({
          rootId: ROOT_ID,
          path: name,
          absolutePath: `${ROOT_PATH}/${name}`,
        }),
      );

      // openSearchHit without root_id
      const bareHit: SearchHit = { ...hit, root_id: undefined };
      openSearchHit(bareHit, vi.fn());
      await Promise.resolve();
      expect(sink).toHaveBeenLastCalledWith(
        expect.objectContaining({
          rootId: ROOT_ID,
          path: name,
          absolutePath: `${ROOT_PATH}/${name}`,
        }),
      );

      // "Add to chat" on search hit (with and without root_id)
      expect(chatRefForSearchHit(hit, searchRoots)).toMatchObject({
        kind: "path-file",
        projectId: PROJECT,
        rootId: ROOT_ID,
        path: name,
      });
      expect(chatRefForSearchHit(bareHit, searchRoots)).toMatchObject({
        kind: "path-file",
        projectId: PROJECT,
        rootId: ROOT_ID,
        path: name,
      });

      // openSourceLocation with exact root address
      sink.mockClear();
      const opened = await openSourceLocation({
        intent: "permanent",
        projectId: PROJECT,
        address: exactRootAddress(ROOT_ID, name),
      });
      expect(opened).toEqual({ status: "opened-in-app" });
      expect(sink).toHaveBeenCalledWith(
        expect.objectContaining({
          rootId: ROOT_ID,
          path: name,
          absolutePath: `${ROOT_PATH}/${name}`,
        }),
      );

      // Selection provenance + filename
      const provEl = document.createElement("span");
      provEl.setAttribute("data-den-source-path", name);
      provEl.setAttribute("data-root-id", ROOT_ID);
      document.body.appendChild(provEl);
      expect(resolveSelectionProvenance(provEl, "snippet")).toMatchObject({
        path: name,
        rootId: ROOT_ID,
      });
      expect(selectionAttachmentFilename(name)).toBe(`${name} (selection).txt`);

      // Briefing target identity distinguishes tricky name from neighbor 'z'
      const idTricky = briefingTargetIdentity({
        root_id: ROOT_ID,
        path: name,
        presentation: "current",
      });
      const idNeighbor = briefingTargetIdentity({
        root_id: ROOT_ID,
        path: NEIGHBOR,
        presentation: "current",
      });
      expect(idTricky).not.toBe(idNeighbor);

      // Walk step lookup matches exact path only
      const stepIdx = walkStepIndexForFile(
        {
          steps: [
            {
              effects: [{ root_id: ROOT_ID, path: NEIGHBOR, file_id: "f-neighbor" }],
            } as never,
            {
              effects: [{ root_id: ROOT_ID, path: name, file_id: "f-tricky" }],
            } as never,
          ],
        } as never,
        { rootId: ROOT_ID, path: name },
      );
      expect(stepIdx).toBe(1);

      // Chat content language keeps exact path
      expect(resolveChatContentLanguage({ title: name, path: name } as never).label).toBeTruthy();

      // Open files surface file-change-preview preserves exact path
      resetProjectFilesForTests();
      applyOpenFilesSurfaceRequest(
        {
          kind: "file-change-preview",
          projectId: PROJECT,
          rootId: ROOT_ID,
          path: name,
          before: "a",
          after: "b",
        },
        searchRoots,
      );
      expect(
        Object.values(projectFilesState(PROJECT).byKey).some((b) => b.path === name),
      ).toBe(true);

      // revealInFileManager ("Open in")
      const invokeReveal = vi.fn(async () => {});
      const abs = `${ROOT_PATH}/${name}`;
      const revealed = await revealInFileManager(abs, [ROOT_PATH], {
        platform: "linux",
        isTauri: true,
        projectId: PROJECT,
        invokeReveal,
      });
      expect(revealed).toEqual({ status: "revealed" });
      expect(invokeReveal).toHaveBeenCalledWith(abs, PROJECT, undefined);

      // Native file drop
      const dropped = classifyDroppedItem(
        { source: "path", absolutePath: abs },
        PROJECT,
        [{ id: ROOT_ID, path: ROOT_PATH, is_primary: true, label: "repo" }],
        "file",
        "linux",
      );
      expect(dropped).toMatchObject({
        kind: "path-file",
        rootId: ROOT_ID,
        path: name,
        absolutePath: abs,
      });

      // Closed tab ring
      const parsedRing = parseClosedBufferRing({
        byProject: {
          [PROJECT]: [
            {
              key: fileBufferKey(ROOT_ID, name),
              rootId: ROOT_ID,
              path: name,
            },
          ],
        },
      });
      expect(parsedRing?.byProject?.[PROJECT]?.[0]?.path).toBe(name);
    });
  });

  it("treats empty path as project folder only when isroot is true, never for non-root rows", () => {
    const nonRoot = document.createElement("div");
    nonRoot.setAttribute("data-files-ctx", "tree-row");
    nonRoot.dataset.root = ROOT_ID;
    nonRoot.dataset.path = "";
    nonRoot.dataset.isdir = "false";
    nonRoot.dataset.isroot = "false";
    document.body.appendChild(nonRoot);
    expect(resolveFilesContextTarget(nonRoot)).toEqual({ surface: "fallback" });

    const rootRow = document.createElement("div");
    rootRow.setAttribute("data-files-ctx", "tree-row");
    rootRow.dataset.root = ROOT_ID;
    rootRow.dataset.path = "";
    rootRow.dataset.name = "repo";
    rootRow.dataset.isdir = "true";
    rootRow.dataset.isroot = "true";
    document.body.appendChild(rootRow);
    expect(resolveFilesContextTarget(rootRow)).toMatchObject({
      surface: "tree-row",
      rootId: ROOT_ID,
      path: ".",
      isDir: true,
      isRoot: true,
    });
  });

  it("ignores events with missing/empty path while still handling space-only filename", () => {
    const neighborKey = openLoaded(NEIGHBOR, "neighbor");
    const spaceKey = openLoaded(" ", "space");
    applyBufferSourceChanged(
      PROJECT,
      "project",
      changeEvent({ op: "delete", path: "" }),
    );
    expect(projectFilesState(PROJECT).byKey[neighborKey]).toBeDefined();
    expect(projectFilesState(PROJECT).byKey[spaceKey]).toBeDefined();
  });

  it("quotes filenames with leading or trailing spaces for display without altering plain names", () => {
    expect(formatDistinctFileName(" z")).toBe("“ z”");
    expect(formatDistinctFileName("z ")).toBe("“z ”");
    expect(formatDistinctFileName(" ")).toBe("“ ”");
    expect(formatDistinctFileName("z")).toBe("z");
    expect(formatDistinctFileName("a\\b")).toBe("a\\b");
    expect(formatDistinctFileName("@foo")).toBe("@foo");
    expect(formatDistinctFileName("")).toBe("");
  });

  it("readFileRowAddress and readBreadcrumbAddress validate required fields without trimming paths", () => {
    const missingRoot = document.createElement("div");
    missingRoot.dataset.path = " ";
    expect(readFileRowAddress(missingRoot)).toBeNull();

    const workerRow = document.createElement("div");
    workerRow.dataset.root = ROOT_ID;
    workerRow.dataset.path = " z";
    workerRow.dataset.name = " z";
    workerRow.dataset.workspaceKey = "ws-key";
    workerRow.dataset.deleted = "true";
    expect(readFileRowAddress(workerRow)).toEqual({
      rootId: ROOT_ID,
      path: " z",
      name: " z",
      isDir: false,
      isRoot: false,
      deleted: true,
      workspaceKey: "ws-key",
    });

    const missingCrumbPath = document.createElement("button");
    missingCrumbPath.dataset.root = ROOT_ID;
    missingCrumbPath.dataset.path = "";
    expect(readBreadcrumbAddress(missingCrumbPath)).toBeNull();
  });

  it("resolveExactRootPath resolves exact paths under a pinned root and rejects escapes", () => {
    const root = { id: ROOT_ID, path: ROOT_PATH, is_primary: true, label: "repo" };
    expect(resolveExactRootPath(root, exactRootAddress(ROOT_ID, "."), "linux")).toEqual({
      absolutePath: ROOT_PATH,
      rootId: ROOT_ID,
    });
    expect(resolveExactRootPath(root, exactRootAddress(ROOT_ID, "../../etc/passwd"), "linux")).toEqual({
      error: "outside_roots",
    });
    expect(resolveExactRootPath({ id: "", path: ROOT_PATH }, exactRootAddress("", "z"), "linux")).toEqual({
      error: "no_roots",
    });
    expect(resolveExactRootPath(root, exactRootAddress(ROOT_ID, ""), "linux")).toEqual({
      error: "empty_path",
    });
    expect(resolveExactRootPath(root, exactRootAddress(ROOT_ID, `${ROOT_PATH}/ z`), "linux")).toEqual({
      absolutePath: `${ROOT_PATH}/ z`,
      rootId: ROOT_ID,
    });
    expect(resolveExactProjectFile({ roots: [root] }, `${ROOT_PATH}/ z`, undefined, "linux")).toEqual({
      absolutePath: `${ROOT_PATH}/ z`,
      rootId: ROOT_ID,
    });
  });

  it("opens chat chips and Markdown links in a second folder, including a real @app folder and leading-space file", async () => {
    const twoRoots = [
      { id: "root-main", path: "/Users/me/repo", is_primary: true, label: "repo" },
      { id: "root-app", path: "/Users/me/app", is_primary: false, label: "app" },
    ];
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    registerOpenSourceProjectLookup(() => ({ roots: twoRoots }));

    // 1. Plain second-folder chat chip: host qualifies path with @app/
    const plainProjection = projectUserMessageParts("", [
      {
        content: "",
        origin: "retrieval",
        authority: "none",
        trust_tier: "untrusted",
        source: "@app/src/a.ts",
        path: "@app/src/a.ts",
        root_id: "root-app",
        media_type: "text/plain",
        reference_kind: "path_file",
      },
    ]);
    const plainTarget = transcriptChipTarget(plainProjection.chips[0]!, twoRoots);
    expect(plainTarget?.address).toEqual(exactRootAddress("root-app", "src/a.ts"));
    await openSourceLocation({ intent: "permanent", projectId: PROJECT, address: plainTarget!.address });
    expect(sink).toHaveBeenLastCalledWith(
      expect.objectContaining({
        rootId: "root-app",
        path: "src/a.ts",
        absolutePath: "/Users/me/app/src/a.ts",
      }),
    );

    // 2. Real folder named @app inside second folder + leading-space file " z":
    // host qualifies with @app/, yielding "@app/@app/ z"; stripping once leaves "@app/ z".
    const nestedProjection = projectUserMessageParts("", [
      {
        content: "",
        origin: "retrieval",
        authority: "none",
        trust_tier: "untrusted",
        source: "@app/@app/ z",
        path: "@app/@app/ z",
        root_id: "root-app",
        media_type: "text/plain",
        reference_kind: "path_file",
      },
    ]);
    const nestedTarget = transcriptChipTarget(nestedProjection.chips[0]!, twoRoots);
    expect(nestedTarget?.address).toEqual(exactRootAddress("root-app", "@app/ z"));
    await openSourceLocation({ intent: "permanent", projectId: PROJECT, address: nestedTarget!.address });
    expect(sink).toHaveBeenLastCalledWith(
      expect.objectContaining({
        rootId: "root-app",
        path: "@app/ z",
        absolutePath: "/Users/me/app/@app/ z",
      }),
    );

    // 3. Plain Markdown link to second folder (display path without rootId)
    const mdHtml = renderMarkdownProjectPathLink("@app/src/a.ts", "@app/src/a.ts", {
      projectId: PROJECT,
    });
    const host = document.createElement("div");
    host.innerHTML = mdHtml;
    document.body.appendChild(host);
    const mdBtn = host.querySelector<HTMLElement>("[data-den-source-path]")!;
    const mdEvt = new MouseEvent("click", { bubbles: true, cancelable: true });
    mdBtn.dispatchEvent(mdEvt);
    onMarkdownProjectPathLinkClick(mdEvt, PROJECT);
    await Promise.resolve();
    expect(sink).toHaveBeenLastCalledWith(
      expect.objectContaining({
        rootId: "root-app",
        path: "src/a.ts",
        absolutePath: "/Users/me/app/src/a.ts",
      }),
    );

    // 4. Host-resolved Markdown link to real @app/ z inside second folder (exact address)
    const exactMdHtml = renderProjectPathButton({
      projectId: PROJECT,
      rootId: "root-app",
      path: "@app/ z",
      entryKind: "file",
      labelHtml: "@app/ z",
      labelText: "@app/ z",
    });
    host.innerHTML = exactMdHtml;
    const exactBtn = host.querySelector<HTMLElement>("[data-den-source-path]")!;
    const exactEvt = new MouseEvent("click", { bubbles: true, cancelable: true });
    exactBtn.dispatchEvent(exactEvt);
    onMarkdownProjectPathLinkClick(exactEvt, PROJECT);
    await Promise.resolve();
    expect(sink).toHaveBeenLastCalledWith(
      expect.objectContaining({
        rootId: "root-app",
        path: "@app/ z",
        absolutePath: "/Users/me/app/@app/ z",
      }),
    );

    for (const active of ["root-app", "root-main"]) {
      for (const [path, relative] of [
        ["@repo/ z", " z"],
        ["@repo/@repo/ z", "@repo/ z"],
        ["./@repo/ z", "@repo/ z"],
        ["@repo", "."],
      ] as const) {
        const target = transcriptChipTarget({ ...plainProjection.chips[0]!, path, rootId: "root-main" }, twoRoots, active);
        expect(target?.address).toEqual(exactRootAddress("root-main", relative));
        if (relative === ".") continue;
        await openSourceLocation({ intent: "permanent", projectId: PROJECT, address: target!.address });
        expect(sink).toHaveBeenLastCalledWith(expect.objectContaining({
          rootId: "root-main", path: relative, absolutePath: `/Users/me/repo/${relative}`,
        }));
      }
    }
    expect(exactAddressFromQualifiedWirePath("root-app", "@app", twoRoots)).toEqual(
      exactRootAddress("root-app", "."),
    );
    expect(exactAddressFromQualifiedWirePath("root-app", "@repo/ z", twoRoots)).toBeNull();
    expect(displaySourcePath("@app/src/a.ts")).toEqual({ kind: "display", path: "@app/src/a.ts" });
  });
});
