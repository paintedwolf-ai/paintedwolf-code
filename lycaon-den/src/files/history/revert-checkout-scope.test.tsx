import { PROJECT, ROOTS, resetProjectFilesViewTest, sourceWorkspace } from "../components/project-files-view-test-harness.ts";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, beforeEach, expect, it, onTestFinished, vi } from "vitest";
import { createLycaonClient } from "../../api/client-impl.ts";
import { createWorktreeChoiceScope } from "../../components/git/worktree-inventory.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import { selectProjectNoticeGroups } from "../../notices/notice-select.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { invokeCommand, resetDispatcherForTests } from "../../shortcuts/dispatcher.ts";
import { createAppStore } from "../../store/app-state.ts";
import { required } from "../../test/at.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { filesControllerFixture } from "../../test/files-controller-fixture.ts";
import { treeRow, treeViewFixture } from "../../test/source-tree-view-fixture.ts";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import { createFileContextActions } from "../commands/file-context-actions.ts";
import { bindFilesCommands } from "../commands/files-command-bindings.ts";
import { ProjectFilesView } from "../components/ProjectFilesView.tsx";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { setFilesStagePaneMode, setSidebarScope } from "../review/review-pane.ts";
import { adoptFilesWorkspaceRoots } from "../source/adopt-files-workspace-roots.ts";
import { workspaceRootCheckout } from "../source/files-checkout-scope.ts";
import { resolveScope } from "../tree/scope-resolution.ts";
import { createFileRestoration } from "./file-restoration-commands.ts";
import { getFileUndoToast, resetFileUndoToastForTests } from "./file-undo-toast.ts";
import { emptyFileVersionHistory } from "./file-version.ts";

const rootId = "r1";
const path = "same.ts";
const workspace = (id: string) => {
  const ws = sourceWorkspace("ws-" + id);
  return { ...ws, roots: ws.roots.map(root => ({
    ...root, branch_id: id === "a" ? "" : "worktree:b", worktree_id: id, repo_id: "repo",
  })) };
};
const side = (content: string | undefined) => content === undefined
  ? { state: "absent", availability: "absent", size_bytes: 0, content: "" }
  : { state: "content", availability: "available", size_bytes: content.length, content, sha256: "sha-" + content };

beforeEach(resetProjectFilesViewTest);
afterEach(() => {
  registerNoticePublisher(null);
  cleanup();
  vi.unstubAllGlobals();
  resetDispatcherForTests();
  resetFileUndoToastForTests();
});

type Operation = "create" | "delete" | "change";
type Start = "tree" | "editor";

function disk(operation: Operation, target: string, unknownCheckout = false) {
  let reviewCheckout = "a";
  const current = operation === "create" ? undefined : "same bytes";
  const files = new Map<string, string | undefined>([["a", current], ["b", current]]);
  const before = new Map<string, string | undefined>([["a", "base-a"], ["b", "base-b"]]);
  if (operation === "delete") before.set(target, undefined);
  const comparisons: URLSearchParams[] = [];
  const mutations: (string | null)[] = [];
  const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
  vi.stubGlobal("fetch", async (url: string, init: RequestInit) => {
    const { origin, pathname, searchParams: query } = new URL(url);
    if (init.method && init.method !== "GET" && init.method !== "HEAD") mutations.push(query.get("worktree_id"));
    if (origin !== "http://fixture.invalid") return json({}, 404);
    const chat = query.get("session_id");
    const id = query.get("worktree_id") ?? (chat === "linked-chat" ? "b" : chat === "review-chat" ? reviewCheckout : "a");
    const bytes = files.get(id);
    if (pathname.endsWith("/workspace")) {
      const ws = workspace(id);
      return json(unknownCheckout ? { ...ws, roots: ws.roots.map(root => ({ ...root, worktree_id: undefined })) } : ws);
    }
    if (pathname.endsWith("/walk")) {
      const ledger = query.get("baseline") !== "commit";
      const op = bytes === undefined ? "delete" : before.get(id) === undefined ? "create" : "write";
      return json({
        baseline: query.get("baseline"), commit_available: true, turns: [], commands: [], git_changes: [],
        files: [{ file_id: ledger ? "file-a" : "", root_id: rootId, path, tip: side(bytes), changed_since_presented: true,
          unpresented_agent_effects: 1, head_match: "differs",
          ...(ledger ? { effects: [{ id: "effect", ordinal: 1, op, origin: "agent" }] }
            : { effects: [], commit: { head: "head-a", op, status: ".M", availability: side(bytes).availability, history_truncated: false } }) }],
      });
    }
    if (pathname.endsWith("/seen")) return json({ files: [] });
    if (pathname.endsWith("/comparison")) {
      comparisons.push(query);
      if (query.has("expected_head") && query.get("expected_head") !== "head-" + (chat === "review-chat" ? "a" : id)) return json({}, 409);
      return json({ in_range: true, truncated: false, location_changed: false, before: side(before.get(id)), after: side(bytes) });
    }
    if (!pathname.endsWith("/source") || !files.has(id)) return json({}, 404);
    if (!init.method || init.method === "GET") return json({ path, ...side(bytes), encoding: "utf-8" });
    const body: { content?: string; base_sha256?: string; path?: string; root_id?: string } = JSON.parse(String(init.body ?? "{}"));
    if ((body.path ?? query.get("path")) !== path || (body.root_id ?? query.get("root_id")) !== rootId) return json({}, 404);
    if (init.method === "POST" ? bytes !== undefined : (body.base_sha256 ?? query.get("base_sha256")) !== side(bytes).sha256) {
      return json({}, 409);
    }
    files.set(id, init.method === "DELETE" ? undefined : body.content);
    return json({ path, root_id: rootId, ...side(files.get(id)) });
  });
  const client = createLycaonClient({ baseUrl: "http://fixture.invalid", apiToken: "fixture" });
  return { client, files, current, before, comparisons, mutations, moveReview: () => { reviewCheckout = "b"; } };
}

async function fixture(start: Start | "review", operation: Operation, ledger = false, tree = "a",
  { unknownCheckout = false, sourceChat, editor = "b" }: { unknownCheckout?: boolean; sourceChat?: string; editor?: "a" | "b" } = {}) {
  const target = start === "editor" ? editor : "a";
  const d = disk(operation, ledger ? "a" : target, unknownCheckout);
  const { client } = d;
  setSidebarScope(PROJECT, { kind: ledger ? "new" : "commit" });
  const subject = ledger || start === "review" ? { sessionId: "review-chat", title: "Review", sessionScoped: true } : null;
  expect((await resolveScope(PROJECT, client, subject)).status).toBe("ready");
  if (start === "review") d.moveReview();
  adoptFilesWorkspaceRoots(PROJECT, workspace(tree));
  const f = filesControllerFixture(PROJECT);
  const key = openFilesBuffer(PROJECT, { rootId, path, rootLabel: "repo", branchId: editor === "b" ? "worktree:b" : "", worktreeId: editor, intent: "permanent" });
  let chat = sourceChat ?? (ledger ? "linked-chat" : "project-chat");
  const scope = { ...f.scope, client: () => client, activeBuffer: () => f.state().byKey[key] ?? null,
    sourceSessionId: () => chat, aimedKey: () => key, versionForBuffer: () => null, setSaveError: vi.fn() };
  const refreshScopeMarks = vi.fn(async () => undefined);
  const restoration = createFileRestoration({
    ...scope, refreshScopeMarks, versionHistoryForBuffer: emptyFileVersionHistory, restoringVersion: () => false,
    setRestoringVersion: vi.fn(), returnToCurrent: vi.fn(), reloadBuffer: vi.fn(),
  });
  if (start === "editor") {
    function Commands() {
      bindFilesCommands({
        scope, appStore: createAppStore(), tree: () => undefined, createTargetDir: () => null,
        showFilesTree: vi.fn(), toggleFilesTree: vi.fn(), treeReveal: { unavailable: () => null },
        revealInTree: vi.fn(), editorPaneEl: () => undefined, readerHandles: new Map(),
        tabs: { moveTab: vi.fn(), cycleTab: vi.fn(), restoreJumpEntry: vi.fn(), openFilesList: vi.fn(), reopenClosedTab: vi.fn() },
        requestCloseTab: vi.fn(), documents: { performSave: vi.fn(), toggleLineEndings: vi.fn() },
        versions: { returnToCurrent: vi.fn(), stepVersion: vi.fn() }, restoration,
        editorActions: { handoffSelectionToChat: vi.fn(), secretScreenReport: vi.fn(), openMarkSecretDialog: vi.fn(),
          buildEditorActionContext: () => null, abortEditorAction: vi.fn() },
        runSourceHistory: vi.fn(), runGoToDefinition: vi.fn(),
      });
      return null;
    }
    render(() => <ResidentPresenceProvider presence="active"><Commands /></ResidentPresenceProvider>);
    expect(invokeCommand("files.revertFileChanges")).toBe("ran");
  } else {
    const actions = createFileContextActions({
      ...scope, resolveRootId: id => id, startTreeCreate: () => undefined,
      copyAbsolutePathRef: vi.fn(), copyRelativePathRef: vi.fn(), activeInfoActions: () => null,
      setMoveError: vi.fn(), setMoveSource: vi.fn(), duplicateEntry: vi.fn(), setTrashConfirm: vi.fn(),
      addPathToChat: vi.fn(), explainFileInReview: vi.fn(), setRenaming: vi.fn(),
      collapseTreeAll: () => undefined, expandTreeAll: () => undefined, requestCloseTab: vi.fn(),
      requestCloseFamily: vi.fn(), openFilesList: vi.fn(), onOpenInNewWindow: () => undefined,
      onOpenFileInNewWindow: () => undefined, openFile: vi.fn(), runFileRevert: restoration.runFileRevert,
      revealInTree: vi.fn(), treeReveal: { action: vi.fn() }, editorContextActions: vi.fn(), setCtxMenu: vi.fn(),
    }).ctxActions();
    required(actions.revertChangedFile)(rootId, path, start);
  }
  await vi.waitFor(() => expect(refreshScopeMarks.mock.calls.length + scope.setSaveError.mock.calls.length).toBeGreaterThan(0));
  const undo = async () => {
    chat = target === "a" ? "linked-chat" : "project-chat";
    adoptFilesWorkspaceRoots(PROJECT, workspace(tree === "a" ? "b" : "a"));
    await restoration.runFileUndo(required(getFileUndoToast(PROJECT)).undo);
  };
  return { ...d, undo, error: scope.setSaveError };
}

for (const start of ["tree", "editor"] as const) {
  it.each(["create", "delete", "change"] as const)(start + " revert and undo %s the file in the originating checkout", async operation => {
    const f = await fixture(start, operation);
    const target = start === "editor" ? "b" : "a";
    const other = target === "a" ? "b" : "a";
    expect(f.error).not.toHaveBeenCalled();
    expect(f.files.get(other)).toBe(f.current);
    expect(f.files.get(target)).toBe(f.before.get(target));
    expect(f.comparisons.map(query => [query.get("root_id"), query.get("path"), query.get("worktree_id")])).toEqual([[rootId, path, target]]);
    await f.undo();
    expect(f.error).not.toHaveBeenCalled();
    expect(f.files.get(other)).toBe(f.current);
    expect(f.files.get(target)).toBe(f.current);
    expect(f.mutations).toEqual([target, target]);
  });
}

it.each(["tree", "editor"] as const)("refuses a recorded comparison from another checkout even with identical %s bytes", async start => {
  const f = await fixture(start, "change", true, "b");
  expect(f.error).toHaveBeenCalledOnce();
  expect(f.mutations).toEqual([]);
  expect(f.files.get("a")).toBe(f.current);
  expect(f.files.get("b")).toBe(f.current);
});

it("keeps the identical open file when the review records a creation in another checkout", async () => {
  const f = await fixture("editor", "delete", true, "b", { sourceChat: "review-chat" });
  expect(f.files.get("b")).toBe("same bytes");
  expect(f.files.get("a")).toBe("same bytes");
  expect(f.mutations).toEqual([]);
  expect(f.comparisons).toEqual([]);
  expect(f.error).toHaveBeenCalledOnce();
});

it("reverts and undoes the creation in the reviewed editor even when the tree shows another checkout", async () => {
  const f = await fixture("editor", "delete", true, "b", { sourceChat: "review-chat", editor: "a" });
  expect(f.error).not.toHaveBeenCalled();
  expect(f.comparisons.map(query => [query.get("file_id"), query.get("session_id")])).toEqual([["file-a", "review-chat"]]);
  expect(f.mutations).toEqual(["a"]);
  expect(f.files.get("a")).toBeUndefined();
  expect(f.files.get("b")).toBe("same bytes");
  await f.undo();
  expect(f.error).not.toHaveBeenCalled();
  expect(f.mutations).toEqual(["a", "a"]);
  expect(f.files.get("a")).toBe("same bytes");
  expect(f.files.get("b")).toBe("same bytes");
});

it("refuses a recorded file when its review checkout cannot be established", async () => {
  const f = await fixture("tree", "change", true, "a", { unknownCheckout: true });
  expect(f.error).toHaveBeenCalledOnce();
  expect(f.comparisons).toEqual([]);
  expect(f.mutations).toEqual([]);
  expect(f.files.get("a")).toBe(f.current);
  expect(f.files.get("b")).toBe(f.current);
});

it("reverts a matching recorded file through its history and retains the checkout on undo", async () => {
  const f = await fixture("tree", "change", true);
  expect(f.error).not.toHaveBeenCalled();
  expect(f.files.get("a")).toBe("base-a");
  expect(f.comparisons.map(query => [query.get("file_id"), query.get("worktree_id"), query.get("session_id")]))
    .toEqual([["file-a", null, "review-chat"]]);
  await f.undo();
  expect(f.mutations).toEqual(["a", "a"]);
  expect(f.files.get("a")).toBe(f.current);
});

// Tree rows expose a restore control only for deleted files. Review exposes all three.
it.each([
  ["files", "create", "a"], ["review", "create", "a"], ["review", "delete", "a"],
  ["review", "change", "a"], ["review", "change", "b"],
] as const)("runs %s %s and undo through mounted controls with tree %s", async (pane, operation, displayed) => {
  const d = disk(operation, "a");
  const appStore = createAppStore();
  appStore.actions.setSidecarStatus("connected");
  if (displayed === "b") {
    const picks = createWorktreeChoiceScope({
      appStore, client: () => null, activeProjectId: () => null, loadRepos: async () => [],
    });
    onTestFinished(picks.dispose);
    appStore.actions.setGitWorktreeTarget(PROJECT, "", "repo", "b");
  }
  setSidebarScope(PROJECT, { kind: "commit" });
  const tree = treeViewFixture([treeRow(".", "directory", true), { ...treeRow(path), deleted: operation === "create" }]);
  const client = stubClient({
    ...required(getLycaonClient()), ...tree.client,
    getSourceWorkspace: d.client.getSourceWorkspace,
    browseProjectSource: vi.fn(async () => ({ workspace_id: "ws-" + displayed, root_id: rootId, dir: ".", watch_complete: true, entries: [] })),
    listProjectSourceWalk: d.client.listProjectSourceWalk,
    getProjectSourceComparison: d.client.getProjectSourceComparison,
    getProjectSource: d.client.getProjectSource,
    createProjectSourceEntry: d.client.createProjectSourceEntry,
    deleteProjectSource: d.client.deleteProjectSource,
    replaceProjectSource: d.client.replaceProjectSource,
  });
  render(() => <ProjectFilesView projectId={PROJECT} appStore={appStore} roots={ROOTS} client={client} />);
  if (pane === "review") setFilesStagePaneMode(PROJECT, "review");
  await waitFor(() => expect(workspaceRootCheckout(PROJECT, rootId)?.worktreeId).toBe(displayed));
  fireEvent.click(await screen.findByTestId(pane === "review" ? "changes-row-revert" : "files-tree-revert"));
  const undo = await screen.findByTestId("file-undo-action");
  expect(d.files.get("a")).toBe(d.before.get("a"));
  expect(d.files.get("b")).toBe(d.current);
  expect(d.comparisons.map(query => query.get("worktree_id"))).toContain("a");
  adoptFilesWorkspaceRoots(PROJECT, workspace("b"));
  fireEvent.click(undo);
  await waitFor(() => expect(d.mutations).toEqual(["a", "a"]));
  expect(d.files.get("a")).toBe(d.current);
  expect(d.files.get("b")).toBe(d.current);
});

it.each([true, false])("refuses a retained review after the chat changes checkout (ledger %s)", async ledger => {
  const f = await fixture("review", "change", ledger, "b");
  expect(f.error).toHaveBeenCalledOnce();
  expect(f.comparisons).toEqual([]);
  expect(f.mutations).toEqual([]);
  expect(f.files.get("a")).toBe(f.current);
  expect(f.files.get("b")).toBe(f.current);
});

it("surfaces a failed or rejected revert to the user even with no editor tab open", async () => {
  const notices = createNoticeStore();
  registerNoticePublisher(notices);
  const d = disk("change", "a");
  const appStore = createAppStore();
  appStore.actions.setSidecarStatus("connected");
  setSidebarScope(PROJECT, { kind: "commit" });
  const tree = treeViewFixture([treeRow(".", "directory", true), treeRow(path)]);
  const client = stubClient({
    ...required(getLycaonClient()), ...tree.client,
    getSourceWorkspace: d.client.getSourceWorkspace,
    getProjectSourceHistory: vi.fn(async () => ({ undo: null, redo: null })),
    browseProjectSource: vi.fn(async () => ({ workspace_id: "ws-a", root_id: rootId, dir: ".", watch_complete: true, entries: [] })),
    listProjectSourceWalk: d.client.listProjectSourceWalk,
    getProjectSourceComparison: vi.fn(async () => { throw new Error("comparison backend exploded"); }),
  });
  render(() => <ProjectFilesView projectId={PROJECT} appStore={appStore} roots={ROOTS} client={client} />);
  setFilesStagePaneMode(PROJECT, "review");
  await waitFor(() => expect(workspaceRootCheckout(PROJECT, rootId)?.worktreeId).toBe("a"));
  fireEvent.click(await screen.findByTestId("changes-row-revert"));
  await waitFor(() => {
    const rows = selectProjectNoticeGroups(notices.index()).find(g => g.projectId === PROJECT)?.notices ?? [];
    expect(rows).toMatchObject([{ code: "files_revert_failed", message: "comparison backend exploded" }]);
  });

  // Synchronous throw inside runFileRevert is also caught and surfaced instead of rejecting.
  const f = filesControllerFixture(PROJECT);
  const setSaveError = vi.fn();
  const restoration = createFileRestoration({
    ...f.scope,
    client: () => stubClient({
      getSourceWorkspace: () => { throw new Error("workspace lookup crashed"); },
    }),
    activeBuffer: () => null,
    sourceSessionId: () => undefined,
    setSaveError,
    refreshScopeMarks: vi.fn(async () => undefined),
    versionHistoryForBuffer: emptyFileVersionHistory,
    restoringVersion: () => false,
    setRestoringVersion: vi.fn(),
    returnToCurrent: vi.fn(),
    reloadBuffer: vi.fn(),
  });
  await expect(restoration.runFileRevert(rootId, path, "tree")).resolves.toBeUndefined();
  expect(setSaveError).toHaveBeenCalledWith("workspace lookup crashed");
  const rows = selectProjectNoticeGroups(notices.index()).find(g => g.projectId === PROJECT)?.notices ?? [];
  expect(rows).toMatchObject([{ code: "files_revert_failed", message: "workspace lookup crashed" }]);
});
