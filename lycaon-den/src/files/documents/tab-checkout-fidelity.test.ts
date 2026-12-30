// @vitest-environment jsdom
import "../../test/document-outbox-fixture.ts";
import { createRoot } from "solid-js";
import { afterEach, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { SourceWorkspace } from "../../api/types.ts";
import { at, required } from "../../test/at.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { filesControllerFixture, controllerSource } from "../../test/files-controller-fixture.ts";
import { adoptFilesWorkspaceRoots } from "../source/adopt-files-workspace-roots.ts";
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
  resetProjectFilesForTests();
  resetClosedBufferRingForTests();
});

function fixture(shown: SourceWorkspace, stale = false) {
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
  const client = stubClient({ openEditorDocument, getProjectSource,
    getProjectSourceFormatSettings: vi.fn(async () => ({ path, root_id: "root", sources: [], config_names: [] })),
  });
  const refresh = vi.fn(() => false);
  const { loader, dispose } = createRoot(dispose => ({
    dispose, loader: createBufferLoading({
      ...f.scope, client: () => client, live: () => true, filesWorkspaceId: () => shown.workspace_id,
      dropFileVersionState: vi.fn(), loadVersionHistory: vi.fn(), setSaveError: vi.fn(), refreshProjectWorkspace: refresh,
    }),
  }));
  const tabs = createFilesTabCommands({
    ...f.scope, aimedKey: () => null, stripOrder: () => f.state().order, tabsElement: () => undefined,
    setSaveError: vi.fn(), dropFileVersionState: vi.fn(), loadBuffer: loader.loadBuffer,
    setBulkClose: vi.fn(), setConfirm: vi.fn(),
  });
  const buffer = () => at(Object.values(f.state().byKey), 0);
  const load = async () => {
    loader.loadBuffer(buffer());
    await vi.waitFor(() => expect(!buffer().loading || refresh.mock.calls.length > 0).toBe(true));
  };
  return { buffer, load, tabs, refresh, dispose, openEditorDocument, getProjectSource };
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
    expect(f.openEditorDocument.mock.calls[0]?.[3]).toEqual(["linked", "second"]);
    expect(f.getProjectSource.mock.calls[0]?.[2]?.worktreeId).toEqual(["linked", "second"]);
    expect(f.refresh).not.toHaveBeenCalled();
    expect(filesBufferText(f.buffer())).toBe("text in linked");
  } finally { f.dispose(); }
});

it.each([["main", "linked"], ["linked", "main"]])("persists a closed %s tab and reopens it over %s", async (id, shown) => {
  const f = fixture(workspace(shown));
  try {
    const key = openFilesBuffer(project, { ...address, branchId: branch(id), worktreeId: id, pinned: true,
      checkoutLabel: "Checkout " + id, decodeAs: "utf-16le" });
    await f.tabs.closeBuffer(key);
    const saved = JSON.stringify(toClosedBufferRingStore());
    resetClosedBufferRingForTests();
    loadClosedBufferRingStore(parseClosedBufferRing(JSON.parse(saved)));
    f.tabs.reopenClosedTab();
    expect(f.buffer()).toMatchObject({ branchId: branch(id), worktreeId: id, pinned: true,
      checkoutLabel: "Checkout " + id, encoding: "utf-16le" });
    await f.load();
    expect(filesBufferText(f.buffer())).toBe("text in " + id);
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
