// @vitest-environment jsdom
import "../../test/document-outbox-fixture.ts";
import { createRoot, flush } from "solid-js";
import { afterEach, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { SourceWorkspace } from "../../api/types.ts";
import { createWorktreeChoiceScope, loadWorktreeInventory, resetWorktreeInventoryForTests } from "../../components/git/worktree-inventory.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import { selectProjectNoticeGroups } from "../../notices/notice-select.ts";
import { createAppStore } from "../../store/app-state.ts";
import { catalogSession, worktreeEntry } from "../../test/worktree-catalog.ts";
import { at, required } from "../../test/at.ts";
import { DocumentFixture } from "../../test/document-fixture.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { filesControllerFixture, controllerSource } from "../../test/files-controller-fixture.ts";
import { adoptFilesWorkspaceRoots } from "../source/adopt-files-workspace-roots.ts";
import { clearOutsideRoot, recordOutsideRoot } from "../source/outside-namespace.ts";
import { configureEditorDocuments, resetEditorDocumentsForTests, resolveEditorDocument } from "./editor-document.ts";
import { createBufferLoading } from "./files-buffer-loading.ts";
import { filesBufferText } from "./files-buffer-state.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "./project-files-buffer-lifecycle.ts";
import {
  loadClosedBufferRingStore, parseClosedBufferRing, resetClosedBufferRingForTests, toClosedBufferRingStore,
} from "../tabs/closed-buffer-ring.ts";
import { createFilesTabCommands } from "../tabs/files-tab-commands.ts";

const project = "tabs";
const path = "same.ts";
const branch = (id: string) => id === "main" ? "" : "worktree:" + id;
const address = { rootId: "root", rootLabel: "Repo", path, intent: "permanent" as const };

function workspace(...ids: string[]): SourceWorkspace {
  return {
    workspace_id: ids.join("+"), session_scoped: false,
    roots: ids.map((id, i) => ({
      id: i ? "other" : "root", path: "/" + id, branch_id: branch(id), repo_id: "repo-" + i, worktree_id: id,
      watch: { state: "live", recursive: true, unwatched_directories: 0 },
    })),
    outside_root_id: "outside", inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
  };
}

afterEach(() => {
  registerNoticePublisher(null);
  resetWorktreeInventoryForTests();
  resetEditorDocumentsForTests();
  resetProjectFilesForTests();
  resetClosedBufferRingForTests();
});

function fixture(shown: SourceWorkspace, stale = false, host?: DocumentFixture) {
  const f = filesControllerFixture(project);
  adoptFilesWorkspaceRoots(project, shown);
  const openEditorDocument = vi.fn<LycaonClient["openEditorDocument"]>()
    .mockRejectedValue(new LycaonApiError("Read only", 422, "source_read_only"));
  const getProjectSource = vi.fn<LycaonClient["getProjectSource"]>(async (_pid, requested, opts) => {
    const ids = typeof opts?.worktreeId === "string" ? [opts.worktreeId] : opts?.worktreeId ?? ["linked"];
    const id = required(ids.find(wt => wt !== "second"));
    return controllerSource("text in " + id, {
      path: requested, file_id: "stable-" + id, workspace_id: stale ? "old" : [...ids].sort().join("+"), writable: false,
    });
  });
  if (host) openEditorDocument.mockResolvedValue(host.snapshot());
  const getSourceWorkspace = vi.fn<LycaonClient["getSourceWorkspace"]>(async (_pid, session, id) => {
    const only = workspace(typeof id === "string" ? id : "main", session ? "second" : "other-main");
    if (!session) at(only.roots, 1).branch_id = "";
    return only;
  });
  const createEditorDocumentSnapshot = vi.fn<LycaonClient["createEditorDocumentSnapshot"]>();
  const client = stubClient({ openEditorDocument, createEditorDocumentSnapshot, getProjectSource, getSourceWorkspace,
    syncEditorDocument: host?.sync, submitEditorDocumentUpdate: host?.submit,
    publishEditorDocumentPresence: vi.fn(async () => undefined), leaveEditorDocument: vi.fn(async () => undefined),
    getProjectSourceFormatSettings: vi.fn(async () => ({ path, root_id: "root", sources: [], config_names: [] })),
  });
  const disconnect = host && configureEditorDocuments(project, () => client, f.scope.sourceSessionId, {
    get: key => f.state().byKey[key], all: () => Object.values(f.state().byKey),
  }, () => shown.workspace_id);
  const refresh = vi.fn(() => false);
  const { loader, dispose } = createRoot(dispose => ({
    dispose, loader: createBufferLoading({
      ...f.scope, client: () => client, live: () => true, filesWorkspaceId: () => shown.workspace_id,
      dropFileVersionState: vi.fn(), loadVersionHistory: vi.fn(), setSaveError: vi.fn(), refreshProjectWorkspace: refresh,
    }),
  }));
  const setSaveError = vi.fn();
  const tabs = createFilesTabCommands({
    ...f.scope, aimedKey: () => null, stripOrder: () => f.state().order, tabsElement: () => undefined,
    setSaveError, dropFileVersionState: vi.fn(), loadBuffer: loader.loadBuffer,
    setBulkClose: vi.fn(), setConfirm: vi.fn(),
  });
  const buffer = () => at(Object.values(f.state().byKey), 0);
  const load = async () => {
    loader.loadBuffer(buffer());
    await vi.waitFor(() => expect(!buffer().loading || refresh.mock.calls.length > 0).toBe(true));
  };
  return { buffer, state: f.state, load, tabs, setSaveError, refresh, openEditorDocument, createEditorDocumentSnapshot, getProjectSource, dispose: () => {
    disconnect?.();
    dispose();
    host?.doc.destroy();
  } };
}

it.each([["main", "linked"], ["linked", "main"]])("loads a restored %s tab while %s is shown", async (id, shown) => {
  const f = fixture(workspace(shown));
  try {
    openFilesBuffer(project, { ...address, branchId: branch(id), worktreeId: id });
    await f.load();
    expect(filesBufferText(f.buffer())).toBe("text in " + id);
    expect(f.buffer().key).toBe("file:stable-" + id);
    expect(f.refresh).not.toHaveBeenCalled();
  } finally { f.dispose(); }
});

it.each([["main", "linked"], ["linked", "main"]])("rejects a non-document read from the displayed %s workspace for a %s tab", async (shown, tab) => {
  const f = fixture(workspace(shown));
  f.getProjectSource.mockResolvedValueOnce(controllerSource("wrong checkout", {
    path, file_id: "stable-" + shown, workspace_id: shown, writable: false,
  }));
  try {
    openFilesBuffer(project, { ...address, branchId: branch(tab), worktreeId: tab });
    await f.load();
    expect(filesBufferText(f.buffer())).toBe("");
    expect(f.buffer().loadError).toBeTruthy();
    expect(f.getProjectSource.mock.calls.map(call => call[2]?.worktreeId)).toEqual([tab]);
    expect(f.refresh).not.toHaveBeenCalled();
  } finally { f.dispose(); }
});

it("loads the original checkout when a two-repository tab falls back to a single-root read", async () => {
  const shown = workspace("a1", "b1");
  const f = fixture(shown);
  try {
    openFilesBuffer(project, { ...address, workspaceId: shown.workspace_id });
    const next = workspace("a2", "b1");
    adoptFilesWorkspaceRoots(project, next);
    shown.workspace_id = next.workspace_id;
    expect(f.buffer()).toMatchObject({ workspaceId: "a1+b1", worktreeId: "a1" });

    f.openEditorDocument.mockRejectedValueOnce(new LycaonApiError("Large file", 422, "source_content_too_large"));
    await f.load();
    expect(f.getProjectSource.mock.calls.map(call => call[2]?.worktreeId)).toEqual(["a1"]);
    expect(f.buffer().loadError).toBeNull();
    expect(filesBufferText(f.buffer())).toBe("text in a1");
    expect(f.refresh).not.toHaveBeenCalled();
  } finally { f.dispose(); }
});

function restoreBranchlessTab(shown: SourceWorkspace, checkout: string, fileId: string) {
  // A restored file ID prevents workspace publication from assigning the tab a branch.
  openFilesBuffer(project, { ...address, fileId });
  if (checkout === "linked") {
    const next = workspace("linked");
    adoptFilesWorkspaceRoots(project, next);
    shown.workspace_id = next.workspace_id;
  }
}

it.each(["unknown", "linked"])("opens a branchless tab by path only when its root is known (%s)", async checkout => {
  const shown = workspace();
  const f = fixture(shown);
  try {
    restoreBranchlessTab(shown, checkout, "stable-linked");
    expect(f.buffer().branchId).toBeUndefined();
    expect(f.buffer().worktreeId).toBeUndefined();
    await f.load();
    if (checkout === "unknown") {
      expect(f.openEditorDocument).not.toHaveBeenCalled();
      expect(f.getProjectSource).not.toHaveBeenCalled();
      expect(f.buffer().loadError).toBeTruthy();
      expect(filesBufferText(f.buffer())).toBe("");
    } else {
      expect(f.openEditorDocument).toHaveBeenCalledExactlyOnceWith(project,
        expect.objectContaining({ root_id: address.rootId, path }), "chat", { worktreeId: "linked" });
      expect(filesBufferText(f.buffer())).toBe("text in linked");
    }
  } finally { f.dispose(); }
});

it.each(["unknown", "linked"])("resolves an editor replica by the branchless tab's root (%s)", async checkout => {
  const shown = workspace();
  const host = new DocumentFixture("linked draft", {
    project_id: project, root_id: address.rootId, path, workspace_id: "linked", branch_id: branch("linked"),
  });
  const f = fixture(shown, false, host);
  try {
    restoreBranchlessTab(shown, checkout, host.wire.file_id);
    expect(f.buffer().branchId).toBeUndefined();
    expect(f.buffer().worktreeId).toBeUndefined();
    const opening = resolveEditorDocument(project, f.buffer());
    if (checkout === "unknown") {
      await expect(opening).rejects.toThrow();
      expect(f.openEditorDocument).not.toHaveBeenCalled();
    } else {
      await expect(opening).resolves.toMatchObject({ documentId: host.wire.id, branchId: branch("linked") });
      expect(f.openEditorDocument).toHaveBeenCalledExactlyOnceWith(project,
        expect.objectContaining({ root_id: address.rootId, path }), "chat", { worktreeId: "linked" });
    }
  } finally { f.dispose(); }
});

it.each([
  { location: "outside", missing: false },
  { location: "outside", missing: true },
  { location: "project", missing: false },
  { location: "project", missing: true },
])("addresses a $location replica exclusively by its namespace (missing document: $missing)", async ({ location, missing }) => {
  const shown = workspace("main");
  const outside = location === "outside";
  const outsideRoot = required(shown.outside_root_id);
  const rootId = outside ? outsideRoot : address.rootId;
  const host = new DocumentFixture("current draft", { project_id: project, root_id: rootId, path, workspace_id: shown.workspace_id });
  const f = fixture(shown, false, host);
  try {
    recordOutsideRoot(project, outsideRoot);
    openFilesBuffer(project, { ...address, rootId, fileId: host.wire.file_id, documentId: missing ? "retired" : undefined });
    f.createEditorDocumentSnapshot.mockRejectedValueOnce(new LycaonApiError("Missing", 404, "editor_document_not_found"));
    await expect(resolveEditorDocument(project, f.buffer())).resolves.toMatchObject({ documentId: host.wire.id });
    if (missing) {
      expect(f.createEditorDocumentSnapshot).toHaveBeenCalledExactlyOnceWith(project, "retired", { client_id: expect.any(String) });
      expect(f.createEditorDocumentSnapshot).toHaveBeenCalledBefore(f.openEditorDocument);
    } else {
      expect(f.createEditorDocumentSnapshot).not.toHaveBeenCalled();
    }
    const locator = outside ? { file_id: host.wire.file_id } : { root_id: rootId, path };
    expect(f.openEditorDocument).toHaveBeenCalledExactlyOnceWith(project, { ...locator, client_id: expect.any(String) },
      "chat", outside ? { checkoutTarget: "project" } : { worktreeId: "main" });
  } finally {
    clearOutsideRoot(project);
    f.dispose();
  }
});

it.each(["main", "linked"])("rejects a stale answer for the displayed %s checkout", async id => {
  const f = fixture(workspace(id), true);
  try {
    openFilesBuffer(project, address);
    await f.load();
    expect(f.refresh).toHaveBeenCalledExactlyOnceWith("old");
    expect(filesBufferText(f.buffer())).toBe("");
  } finally { f.dispose(); }
});

it("opens a displayed file with both repositories in the workspace", async () => {
  const f = fixture(workspace("linked", "second"));
  try {
    openFilesBuffer(project, address);
    await f.load();
    expect(f.openEditorDocument.mock.calls[0]?.[3]).toEqual({ worktreeId: ["linked", "second"] });
    expect(f.getProjectSource.mock.calls[0]?.[2]?.worktreeId).toEqual(["linked", "second"]);
    expect(f.refresh).not.toHaveBeenCalled();
    expect(filesBufferText(f.buffer())).toBe("text in linked");
  } finally { f.dispose(); }
});

it.each([
  { own: "linked", refused: "second" },
  { own: "linked", refused: "linked" },
  { own: "main", refused: "second" },
  { own: "main", refused: "main" },
])("reads the $own tab only if it survives removal of $refused", async ({ own, refused }) => {
  const shown = workspace(own, "second");
  const f = fixture(shown);
  const appStore = createAppStore();
  const inventory = stubClient({
    listGitWorktrees: async (_pid: string, repo: string) => {
      const id = repo === "repo-0" ? own : "second";
      return { repo_id: repo, worktrees: [worktreeEntry(id, { available: id !== refused,
        is_project_checkout: id === "main", kind: id === "main" ? "primary" : "linked" })],
        ...(id === "main" ? { project_checkout_id: "main", bound_worktree_id: "linked" } : {}) };
    },
  });
  const scope = createWorktreeChoiceScope({ appStore, client: () => inventory, activeProjectId: () => null, loadRepos: async () => [] });
  try {
    appStore.actions.setCurrentSession(catalogSession("chat", project));
    appStore.actions.setGitWorktreeTarget(project, "chat", "repo-0", own);
    appStore.actions.setGitWorktreeTarget(project, "chat", "repo-1", "second");
    flush();
    openFilesBuffer(project, address);
    f.getProjectSource.mockRejectedValueOnce(new LycaonApiError("Checkout removed", 409, "worktree_unavailable"));
    f.getProjectSource.mockImplementationOnce(async (_pid, requested, opts) => {
      // Publish the refreshed workspace before its source answer lands.
      const next = workspace(own, "other-main");
      at(next.roots, 1).branch_id = "";
      adoptFilesWorkspaceRoots(project, next);
      shown.workspace_id = next.workspace_id;
      const ids = opts?.worktreeId;
      const selected = typeof ids === "string" ? ids : ids?.[0];
      return controllerSource("text in " + selected, { path: requested, workspace_id: next.workspace_id, writable: false });
    });
    await f.load();
    const reads = f.getProjectSource.mock.calls.map(call => call[2]?.worktreeId);
    expect(reads[0]).toEqual([own, "second"]);
    expect(scope.pickedWorktreeIds(project)).toEqual([refused === own ? "second" : own]);
    if (refused === own) {
      expect(reads).toHaveLength(1);
      expect(f.buffer().loadError).toBeTruthy();
      expect(filesBufferText(f.buffer())).toBe("");
    } else {
      expect(reads.slice(1)).toEqual([[own]]);
      expect(filesBufferText(f.buffer())).toBe("text in " + own);
      expect(f.buffer().loadError).toBeNull();
    }
  } finally {
    scope.dispose();
    f.dispose();
  }
});

it.each([["main", "linked"], ["linked", "main"]])("persists a closed %s tab and reopens it over %s", async (id, shown) => {
  const f = fixture(workspace(shown));
  try {
    await loadWorktreeInventory(stubClient({
      listGitWorktrees: async () => ({
        repo_id: "repo-0",
        project_checkout_id: "main",
        worktrees: [
          worktreeEntry("main", { available: true, is_project_checkout: true, kind: "primary" }),
          worktreeEntry("linked", { available: true, is_project_checkout: false, kind: "linked" }),
        ],
      }),
    }), project, "", "repo-0");
    const key = openFilesBuffer(project, { ...address, branchId: branch(id), worktreeId: id, pinned: true,
      checkoutLabel: "Checkout " + id, decodeAs: "utf-16le" });
    await f.tabs.closeBuffer(key);
    const saved = JSON.stringify(toClosedBufferRingStore());
    expect(saved).not.toContain("worktreeId");
    resetClosedBufferRingForTests();
    loadClosedBufferRingStore(parseClosedBufferRing(JSON.parse(saved)));
    f.tabs.reopenClosedTab();
    expect(f.buffer()).toMatchObject({ branchId: branch(id), worktreeId: id, pinned: true,
      checkoutLabel: "Checkout " + id, encoding: "utf-16le" });
    await f.load();
    expect(filesBufferText(f.buffer())).toBe("text in " + id);
  } finally { f.dispose(); }
});

it.each(["unavailable", "removed"] as const)("refuses to reopen a closed linked-worktree tab when its checkout is %s instead of opening main", async mode => {
  const notices = createNoticeStore();
  registerNoticePublisher(notices);
  const f = fixture(workspace("main"));
  try {
    await loadWorktreeInventory(stubClient({
      listGitWorktrees: async () => ({
        repo_id: "repo-0",
        project_checkout_id: "main",
        worktrees: [
          worktreeEntry("main", { available: true, is_project_checkout: true, kind: "primary" }),
          ...(mode === "unavailable"
            ? [worktreeEntry("linked", { available: false, is_project_checkout: false, kind: "linked" })]
            : []),
        ],
      }),
    }), project, "", "repo-0");
    loadClosedBufferRingStore({ byProject: { [project]: [{
      key: "linked", rootId: "root", path, branchId: "worktree:linked",
    }] } });
    f.tabs.reopenClosedTab();
    expect(Object.keys(f.state().byKey)).toEqual([]);
    expect(f.setSaveError).toHaveBeenCalledWith("That checkout is no longer available.");
    const projectNotices = selectProjectNoticeGroups(notices.index()).find(g => g.projectId === project)?.notices ?? [];
    expect(projectNotices).toMatchObject([{ code: "files_reopen_checkout_unavailable", message: "That checkout is no longer available." }]);
  } finally { f.dispose(); }
});

it.each(["legacy", "primary"])("never falls back to the linked checkout for a %s entry without a checkout ID", async kind => {
  const f = fixture(workspace("linked"));
  try {
    loadClosedBufferRingStore({ byProject: { [project]: [{
      key: "primary", rootId: "root", path, ...(kind === "primary" ? { branchId: "" } : {}),
    }] } });
    f.tabs.reopenClosedTab();
    await f.load();
    expect(f.openEditorDocument).not.toHaveBeenCalled();
    expect(f.getProjectSource).not.toHaveBeenCalled();
    expect(f.buffer().loadError).toBeTruthy();
    expect(filesBufferText(f.buffer())).toBe("");
  } finally { f.dispose(); }
});

// A document ID restores one branch. The chat's selection for the other repository is absent.
it.each([
  { id: "linked", response: "linked+other-main", second: true, outcome: "load" },
  { id: "main", response: "main+other-main", second: true, outcome: "load" },
  { id: "linked", response: "old", second: false, outcome: "refresh" },
  { id: "linked", response: "old", second: true, outcome: "refresh" },
  { id: "linked", response: "main+other-main", second: true, outcome: "wrong branch" },
])("restores $id by document ID with workspace $response and second pick $second ($outcome)", async ({ id, response, second, outcome }) => {
  const host = new DocumentFixture("retained " + id, {
    id: "retained", project_id: project, root_id: address.rootId, path, workspace_id: response,
    branch_id: outcome === "wrong branch" ? "" : branch(id),
  });
  const f = fixture(second ? workspace(id, "second") : workspace(id), false, host);
  try {
    openFilesBuffer(project, { ...address, documentId: host.wire.id, worktreeId: id, branchId: branch(id) });
    await f.load();
    expect(f.openEditorDocument).toHaveBeenCalledOnce();
    expect(f.openEditorDocument.mock.calls[0]?.[1].document_id).toBe(host.wire.id);
    expect(f.openEditorDocument.mock.calls[0]?.[3]).toBeUndefined();
    expect(f.getProjectSource).not.toHaveBeenCalled();
    if (outcome === "load") {
      expect(f.refresh).not.toHaveBeenCalled();
      await vi.waitFor(() => expect(filesBufferText(f.buffer())).toBe("retained " + id));
      expect(f.buffer()).toMatchObject({ documentId: host.wire.id, worktreeId: id, branchId: branch(id) });
    } else {
      expect(filesBufferText(f.buffer())).toBe("");
      if (outcome === "refresh") expect(f.refresh).toHaveBeenCalledExactlyOnceWith(response);
      else expect(f.buffer().loadError).toBeTruthy();
    }
  } finally { f.dispose(); }
});
