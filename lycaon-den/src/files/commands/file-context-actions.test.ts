// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import { mockAttachmentCapabilities } from "../../api/mocks/fixtures.ts";
import type { ProjectRoot, SourceChatLocation } from "../../api/types.ts";
import { pendingAttachmentsForSession, resetComposerAttachmentsForTests } from "../../chat/composer/composer-attachment-store.ts";
import { resetComposerDocumentStoreForTests } from "../../chat/composer/composer-document-store.ts";
import { pendingChatDestinationRequest, resetChatDestinationForTests, settleChatDestination } from "../../chat/composer/chat-destination.ts";
import { promptPartsFromPendingAttachments } from "../../chat/composer/prompt-parts.ts";
import { setStatusChipNavigationSink } from "../../chat/status/status-navigation-sink.ts";
import { resetContributionStoreForTest } from "../../contributions/contribution-store.ts";
import { seedStockFrame } from "../../contributions/stock-frame-test.ts";
import { reportSurfaceFailure } from "../../notices/surface-failure.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { readPathBytes } from "../../platform/files/read-path-bytes.ts";
import { setPreflightReport } from "../../platform/persistence/preflight-report.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { required } from "../../test/at.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { copyToClipboard } from "../../utils/clipboard.ts";
import { ensureProject, projectFilesState, setFilesStore, type FileBuffer } from "../documents/files-buffer-state.ts";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { chatLocationsEpoch, recordChatLocations } from "../source/chat-locations.ts";
import { recordOutsideRoot } from "../source/outside-namespace.ts";
import { clearWorkerWorkspacesForTests, recordWorkerWorkspaces } from "../source/worker-workspaces.ts";
import { createFileContextActions, createFilePathIntents } from "./file-context-actions.ts";
import { filesContextMenuItems } from "./project-files-context-menu.ts";

vi.mock("../../notices/surface-failure.ts", async importOriginal => ({
  ...await importOriginal<typeof import("../../notices/surface-failure.ts")>(),
  reportSurfaceFailure: vi.fn(),
}));
vi.mock("../../utils/clipboard.ts", async importOriginal => ({
  ...await importOriginal<typeof import("../../utils/clipboard.ts")>(),
  copyToClipboard: vi.fn(),
}));
vi.mock("../../platform/files/read-path-bytes.ts", () => ({
  readPathBytes: vi.fn(),
  importPathKind: vi.fn(),
}));

const filesRoots = (): ProjectRoot[] => [{
  id: "attached", label: "project", path: "/home/me/project", is_primary: true,
  kind: "attached", added_at: "2026-01-01T00:00:00Z",
}];
const location: SourceChatLocation = {
  id: "loc", root_id: "outside", session_id: "chat", kind: "folder", label: "notes",
  anchor: "home/me/notes", path: "/home/me/notes", available: true, hidden: false,
};
function actionsFor(project: string, client: () => LycaonClient | null, openFileInNewWindow?: (rootId: string, path: string, title: string, fileId?: string) => void,
  activeBuffer: () => FileBuffer | null = () => null) {
  const projectId = () => project;
  const paths = createFilePathIntents({
    projectId, filesRoots, activeBuffer, rootLabelFor: () => "project", openReviewRowFile: vi.fn(),
  });
  return createFileContextActions({
    projectId, client, filesRoots, activeBuffer, state: () => projectFilesState(projectId()),
    sourceSessionId: () => "chat", resolveRootId: id => id, startTreeCreate: () => undefined,
    ...paths,
    setMoveError: vi.fn(), setMoveSource: vi.fn(), duplicateEntry: vi.fn(), setTrashConfirm: vi.fn(),
    setRenaming: vi.fn(), collapseTreeAll: () => undefined, expandTreeAll: () => undefined,
    requestCloseTab: vi.fn(), requestCloseFamily: vi.fn(), openFilesList: vi.fn(),
    onOpenInNewWindow: () => undefined, onOpenFileInNewWindow: () => openFileInNewWindow,
    openFile: vi.fn(), runFileRevert: vi.fn(async () => undefined), revealInTree: vi.fn(),
    treeReveal: { action: vi.fn() }, editorContextActions: vi.fn(), setCtxMenu: vi.fn(),
  }).ctxActions();
}

afterEach(() => {
  setStatusChipNavigationSink(null);
  resetContributionStoreForTest();
  resetChatDestinationForTests();
  resetComposerAttachmentsForTests();
  resetComposerDocumentStoreForTests();
  resetAppStateSnapshotForTests();
  setLycaonClientForTest(null);
  vi.clearAllMocks();
});

it("opens approvals and refreshes the tree only after the host hides a location", async () => {
  const project = "hide-location-project";
  seedStockFrame();
  recordOutsideRoot(project, location.root_id);
  const navigate = vi.fn();
  setStatusChipNavigationSink(navigate);
  const updateSourceChatLocation = vi.fn<LycaonClient["updateSourceChatLocation"]>()
    .mockResolvedValueOnce({ ...location, hidden: true })
    .mockRejectedValueOnce(new Error("Location unavailable"));
  const connected = stubClient({ updateSourceChatLocation });
  let client: LycaonClient | null = connected;
  const actions = actionsFor(project, () => client);
  const items = filesContextMenuItems({
    surface: "tree-row", rootId: location.root_id, path: location.anchor, name: location.label,
    isDir: true, isRoot: true, outsideLocation: location.id,
  }, actions) ?? [];
  const select = (id: string) => required(required(items.find(item => item.testId === id)).onSelect)();

  select("files-ctx-manage-location-access");
  expect(navigate).toHaveBeenCalledExactlyOnceWith({ kind: "project-configuration", section: "approvals" });
  select("files-ctx-copy-path");
  expect(copyToClipboard).toHaveBeenCalledExactlyOnceWith(location.path);

  const epoch = chatLocationsEpoch(project);
  select("files-ctx-hide-location");
  expect(updateSourceChatLocation).toHaveBeenCalledExactlyOnceWith(project, location.id, { hidden: true });
  expect(chatLocationsEpoch(project)).toBe(epoch);
  await vi.waitFor(() => expect(chatLocationsEpoch(project)).toBe(epoch + 1));
  select("files-ctx-hide-location");
  await vi.waitFor(() => expect(reportSurfaceFailure).toHaveBeenCalledWith(
    expect.objectContaining({ code: "files_location_hide_failed" }), "Location unavailable", project,
  ));
  expect(chatLocationsEpoch(project)).toBe(epoch + 1);

  client = null;
  select("files-ctx-hide-location");
  expect(updateSourceChatLocation).toHaveBeenCalledTimes(2);
});

it("scopes external folder and file targets only to the displayed checkout", () => {
  const project = "external-checkout";
  ensureProject(project);
  const { openInTarget } = actionsFor(project, () => null);
  const root = filesRoots()[0]!;
  for (const path of [root.path, root.path + "-other"]) {
    setFilesStore(project, (state) => {
      state.rootCheckouts[root.id] = { path, worktreeId: "linked", branchId: "worktree:linked" };
    });
    for (const isDir of [true, false]) {
      const target = openInTarget?.({
        surface: "tree-row", rootId: root.id, path: "item", name: "item", isDir, isRoot: false,
      });
      expect(target?.absolutePath).toBe(root.path + "/item");
      expect(target?.entryKind).toBe(isDir ? "folder" : "file");
      expect(target?.worktreeId).toBe(path === root.path ? "linked" : undefined);
    }
  }
});

it("preserves an outside file's host address and unavailable state when opening it externally", () => {
  const project = "external-file-project";
  recordOutsideRoot(project, location.root_id);
  const { openInTarget } = actionsFor(project, () => null);
  expect(openInTarget?.({
    surface: "tree-row", rootId: location.root_id, path: location.anchor + "/notes.txt", name: "notes.txt",
    isDir: false, isRoot: false, outsideLocation: location.id, deleted: true,
  })).toEqual({
    absolutePath: location.path + "/notes.txt", projectId: project, projectRoots: ["/home/me/project"], entryKind: "file",
    unavailable: "This file is not present on disk.",
  });
});

it("opens a file outside the project in a new window by the ID the host gives it", async () => {
  const project = "outside-window-project";
  recordOutsideRoot(project, location.root_id);
  recordChatLocations(project, [location]);
  const path = location.anchor + "/today.txt";
  const openChatLocationFile = vi.fn().mockResolvedValue({ root_id: location.root_id, path, file_id: "outside-file" });
  const openWindow = vi.fn();
  const actions = actionsFor(project, () => stubClient({ openChatLocationFile }), openWindow);
  const open = (rootId: string, rowPath: string, outsideLocation?: string) => {
    const items = filesContextMenuItems({
      surface: "tree-row", rootId, path: rowPath, name: "today.txt", isDir: false, isRoot: false, outsideLocation,
    }, actions) ?? [];
    required(required(items.find(item => item.testId === "files-ctx-open-window")).onSelect)();
  };
  open(location.root_id, path, location.id);
  await vi.waitFor(() => expect(openWindow).toHaveBeenLastCalledWith(location.root_id, path, "today.txt", "outside-file"));
  expect(openChatLocationFile).toHaveBeenCalledExactlyOnceWith(project, location.id, { path: "today.txt" });
  open("attached", "today.txt");
  await vi.waitFor(() => expect(openWindow).toHaveBeenLastCalledWith("attached", "today.txt", "today.txt", undefined));
  expect(openChatLocationFile).toHaveBeenCalledOnce();
});

it("stages a repo PPTX document and reference without submitting, surfaces failures, and ignores chooser cancel", async () => {
  const project = "pptx-project";
  setPreflightReport({ overall: "ok", probes: [], attachment_capabilities: mockAttachmentCapabilities });
  const uploadAttachment = vi.fn().mockResolvedValue({
    blob_id: "e".repeat(64),
    filename: "deck.pptx",
    kind: "document",
    mime: "application/vnd.openxmlformats-officedocument.presentationml.presentation",
    bytes: 24,
  });
  const sendPrompt = vi.fn();
  const connected = stubClient({ uploadAttachment, sendPrompt });
  setLycaonClientForTest(connected);
  vi.mocked(readPathBytes).mockResolvedValue(new TextEncoder().encode("PK\x03\x04slide-2-content"));

  const actions = actionsFor(project, () => connected);
  const items = filesContextMenuItems({
    surface: "tree-row", rootId: "attached", path: "slides/deck.pptx", name: "deck.pptx",
    isDir: false, isRoot: false,
  }, actions) ?? [];
  const selectAddToChat = () => required(required(items.find(item => item.testId === "files-ctx-add-to-chat")).onSelect)();

  // Selecting a chat stages both document payload and path-file reference without submitting
  selectAddToChat();
  expect(pendingChatDestinationRequest()).toMatchObject({ projectId: project });
  settleChatDestination({ projectId: project, sessionId: "chat-1" });
  await vi.waitFor(() => expect(pendingAttachmentsForSession("chat-1")).toHaveLength(2));
  expect(promptPartsFromPendingAttachments(pendingAttachmentsForSession("chat-1"))).toEqual({
    attachments: [{ blob_id: "e".repeat(64) }],
    references: [{ kind: "path-file", project_id: project, root_id: "attached", path: "slides/deck.pptx" }],
    secrets: [],
  });
  expect(sendPrompt).not.toHaveBeenCalled();
  expect(reportSurfaceFailure).not.toHaveBeenCalled();

  // Canceling the chooser is normal and surfaces no error
  vi.mocked(readPathBytes).mockClear();
  selectAddToChat();
  expect(pendingChatDestinationRequest()).toMatchObject({ projectId: project });
  settleChatDestination(null);
  await Promise.resolve();
  expect(readPathBytes).not.toHaveBeenCalled();
  expect(reportSurfaceFailure).not.toHaveBeenCalled();

  // Staging failure surfaces the reason at the Files surface without leaving partial attachments
  vi.mocked(readPathBytes).mockRejectedValueOnce({ code: "attachment_too_large" });
  selectAddToChat();
  settleChatDestination({ projectId: project, sessionId: "chat-2" });
  await vi.waitFor(() => expect(reportSurfaceFailure).toHaveBeenCalledWith(
    expect.objectContaining({ code: "files_add_to_chat_failed" }),
    "Attachment is too large for one message",
    project,
  ));
  expect(pendingAttachmentsForSession("chat-2")).toEqual([]);
});

it("formats worker paths, refuses external open/mutations on worker targets, and copies worker tab paths", () => {
  const project = "worker-actions-project";
  clearWorkerWorkspacesForTests();
  recordWorkerWorkspaces(project, [{
    workspace_key: "ws-1",
    preparation: 1,
    binding_job_id: "job-1",
    label: "Audit imports",
    worker_name: "Audit imports",
    state: "ready",
    incarnation: "inc-1",
    roots: [{ captured_root_id: "attached", label: "project", is_primary: false, display_prefix: "@R2/" }],
  }]);
  const workerKey = openFilesBuffer(project, {
    rootId: "attached",
    rootLabel: "project",
    path: "src/config.ts",
    intent: "permanent",
    workspaceKey: "ws-1",
    incarnation: "inc-1",
    workerLabel: "Audit imports",
    workerDisplayPrefix: "@R2/",
  });
  const setRenaming = vi.fn();
  const setTrashConfirm = vi.fn();
  const projectId = () => project;
  const activeBuffer = () => null;
  const paths = createFilePathIntents({
    projectId, filesRoots, activeBuffer, rootLabelFor: () => "project", openReviewRowFile: vi.fn(),
  });
  const actions = createFileContextActions({
    projectId, client: () => null, filesRoots, activeBuffer, state: () => projectFilesState(project),
    sourceSessionId: () => "chat", resolveRootId: id => id, startTreeCreate: () => undefined,
    ...paths,
    setMoveError: vi.fn(), setMoveSource: vi.fn(), duplicateEntry: vi.fn(), setTrashConfirm,
    setRenaming, collapseTreeAll: () => undefined, expandTreeAll: () => undefined,
    requestCloseTab: vi.fn(), requestCloseFamily: vi.fn(), openFilesList: vi.fn(),
    onOpenInNewWindow: () => undefined, onOpenFileInNewWindow: () => undefined,
    openFile: vi.fn(), runFileRevert: vi.fn(async () => undefined), revealInTree: vi.fn(),
    treeReveal: { action: vi.fn() }, editorContextActions: vi.fn(), setCtxMenu: vi.fn(),
  }).ctxActions();

  expect(actions.hasProjectRoot?.("attached")).toBe(true);
  expect(actions.hasProjectRoot?.("unknown")).toBe(false);
  expect(actions.isWorkerTab?.(workerKey)).toBe(true);
  expect(actions.openInTarget?.({
    surface: "tree-row", rootId: "attached", path: "src/config.ts", name: "config.ts",
    isDir: false, isRoot: false, workspaceKey: "ws-1",
  })).toBeNull();

  actions.copyWorkerPath?.("ws-1", "attached", "src/config.ts");
  expect(copyToClipboard).toHaveBeenCalledWith("Audit imports: @R2/src/config.ts");

  vi.mocked(copyToClipboard).mockClear();
  actions.copyTabPath(workerKey);
  expect(copyToClipboard).toHaveBeenCalledWith("Audit imports: @R2/src/config.ts");

  actions.renameTab(workerKey);
  actions.trashTab(workerKey);
  expect(setRenaming).not.toHaveBeenCalled();
  expect(setTrashConfirm).not.toHaveBeenCalled();
  clearWorkerWorkspacesForTests();
});

it("copies the address a project file's menus and info card name", () => {
  const project = "copy-address-project";
  const key = openFilesBuffer(project, { rootId: "attached", rootLabel: "project", path: "src/app.ts", intent: "permanent" });
  const activeBuffer = () => projectFilesState(project).byKey[key] ?? null;
  const info = createFilePathIntents({
    projectId: () => project, filesRoots, activeBuffer, rootLabelFor: () => "project", openReviewRowFile: vi.fn(),
  }).activeInfoActions();
  const actions = actionsFor(project, () => null, undefined, activeBuffer);
  const copied = (copy: () => void) => {
    vi.mocked(copyToClipboard).mockClear();
    copy();
    return vi.mocked(copyToClipboard).mock.calls;
  };

  expect(copied(() => actions.copyTabPath(key))).toEqual([["/home/me/project/src/app.ts"]]);
  expect(copied(() => actions.copyTabRelativePath(key))).toEqual([["src/app.ts"]]);
  expect(copied(() => actions.copyPathLine("", 12))).toEqual([["/home/me/project/src/app.ts:12"]]);
  expect(copied(() => actions.copyRelativePathLine("", 12))).toEqual([["src/app.ts:12"]]);
  expect(copied(() => info?.copyPath())).toEqual([["/home/me/project/src/app.ts"]]);
  expect(copied(() => info?.copyRelativePath())).toEqual([["src/app.ts"]]);
});
