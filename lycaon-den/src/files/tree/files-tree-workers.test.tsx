import { afterEach, describe, expect, it, vi, beforeEach } from "vitest";
import { render, fireEvent, screen, waitFor } from "@solidjs/testing-library";
import { LycaonApiError } from "../../api/http.ts";
import type {
  ProjectRoot,
  RestoreWorkerWorkspaceResponse,
  SourceChatLocation,
  SourceTreeFrame,
  SourceTreeIntent,
  SourceTreeRow,
  SourceTreeSection,
  SourceTreeView,
  WorkerHistoryRound,
  WorkerTask,
  WorkerWorkspaceDescriptor,
} from "../../api/types.ts";
import type { SourceViewsClient } from "../../api/source-views-client.ts";
import { buildPagedTreeModel } from "./files-tree-paged-model.ts";
import { FilesTree } from "./FilesTree.tsx";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import type { FilesTreeHandle } from "./files-tree-context.ts";
import { FilesNavigationPane } from "../components/FilesNavigationPane.tsx";
import { briefingSelectionForBuffer } from "../components/file-briefing-target.ts";
import { createSourceHistoryCommands } from "../history/project-files-history.ts";
import type { LifecycleHooks } from "../commands/project-files-lifecycle.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { saveWorkerTreeDisclosures } from "./files-tree-intent-state.ts";
import { takeProjectFilesRevealRequest } from "./project-files-reveal.ts";
import { applySourceChangesEvent } from "../source/source-events.ts";
import {
  clearWorkerWorkspacesForTests,
  recordWorkerWorkspaces,
  requestWorkerWorkspacesRefresh,
  resolveWorkerBufferFacts,
  restoreWorkerWorkspace,
  workerRestoreState,
  workerWorkspaceDescriptor,
} from "../source/worker-workspaces.ts";
import { WorkerDocumentBanner } from "../editor/WorkerDocumentBanner.tsx";
import { clearFilesStoresForTests, projectFilesState } from "../documents/files-buffer-state.ts";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { applyProjectSourceLoadFailure } from "../components/project-files-load-error.ts";
import { WorkerRoundEntryActions } from "../../components/worker/WorkerRoundEntryActions.tsx";
import {
  registerOpenFilesSurfaceSink,
  resetOpenFilesSurfaceForTests,
} from "../../platform/navigation/open-files-surface.ts";

const ROOTS: ProjectRoot[] = [
  { id: "r1", label: "app", path: "/repo/app", is_primary: true, kind: "attached", added_at: "2026-01-01T00:00:00Z" },
];

function createWorkerTreeFixture(args: {
  roots: ProjectRoot[];
  rows: SourceTreeRow[];
  sections: SourceTreeSection[];
  worker_workspaces: WorkerWorkspaceDescriptor[];
  outside_locations?: SourceChatLocation[];
}) {
  const createdIntents: SourceTreeIntent[] = [];
  let viewState: SourceTreeView = {
    kind: "tree",
    id: "view-1",
    workspace_id: "w1",
    roots: args.roots,
    outside_locations: args.outside_locations ?? [],
    worker_workspaces: args.worker_workspaces,
    intent: { include_workers: true },
    state: "ready",
    intent_revision: "ir-1",
    projection_revision: "pr-1",
    expires_at: new Date(Date.now() + 60_000).toISOString(),
    extent: { rows: args.rows.length, complete: true },
    loading_directories: 0,
  };
  const client: SourceViewsClient = {
    createSourceView: vi.fn(async (_project, req) => {
      if (req.kind !== "tree") throw new Error("expected tree");
      createdIntents.push(req.intent);
      viewState = { ...viewState, intent: req.intent };
      return viewState;
    }),
    getSourceView: vi.fn(async () => viewState),
    releaseSourceView: vi.fn(async () => undefined),
    createSourcePresentation: vi.fn(async () => ({ id: "pres-" + viewState.projection_revision, view: viewState })),
    releaseSourcePresentation: vi.fn(async () => undefined),
    getSourceViewRows: vi.fn(async (_project, id, query) => {
      const start = query.offset ?? 0;
      const end = Math.min(args.rows.length, start + (query.limit ?? 200));
      const frame: SourceTreeFrame = {
        kind: "tree",
        view_id: id,
        intent_revision: viewState.intent_revision,
        projection_revision: viewState.projection_revision,
        sections: args.sections,
        extent: viewState.extent,
        span: { start, end },
        anchor: args.rows[start]?.address ?? { root_id: "r1", path: "." },
        rows: args.rows.slice(start, end),
        ancestors: [],
      };
      return frame;
    }),
    applySourceViewIntent: vi.fn(async () => viewState),
    locateSourceView: vi.fn(async () => ({
      kind: "tree" as const,
      view_id: "view-1",
      projection_revision: "pr-1",
      pending: false,
      visible: true,
      index: 0,
      address: { root_id: "r1", path: "." },
    })),
    replaceSourceViewportInterest: vi.fn(async () => undefined),
    releaseSourceViewportInterest: vi.fn(async () => undefined),
  } as unknown as SourceViewsClient;
  return {
    client, createdIntents,
    replace(workspace: WorkerWorkspaceDescriptor, rows: SourceTreeRow[]) {
      args.rows = rows;
      viewState = { ...viewState, worker_workspaces: [workspace], projection_revision: "pr-2",
        extent: { rows: rows.length, complete: true } };
      requestWorkerWorkspacesRefresh();
    },
  };
}

function workerDescriptor(overrides: Partial<WorkerWorkspaceDescriptor> = {}): WorkerWorkspaceDescriptor {
  return {
    workspace_key: "ws-1",
    worker_record_id: "rec-1",
    preparation: 1,
    binding_job_id: "job-1",
    label: "Audit imports",
    worker_name: "Audit imports",
    state: "ready",
    incarnation: "inc-1",
    roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
    ...overrides,
  };
}

/** The History round of the worker's live job. */
function jobRound(worker: WorkerTask): WorkerHistoryRound {
  return { ordinal: worker.round ?? 1, worker_id: worker.id, created_at: worker.created_at };
}

describe("buildPagedTreeModel with Workers section", () => {
  it("inserts workers-section heading with section-gap and forbids drafts inside worker workspaces", () => {
    const rows: SourceTreeRow[] = [
      { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
      { address: { root_id: "r1", path: "index.ts" }, name: "index.ts", kind: "file", depth: 1, expanded: false },
      {
        address: { workspace_key: "ws-1", root_id: "ws-1", path: "." },
        name: "Audit imports",
        kind: "workspace",
        depth: 0,
        expanded: true,
        workspace_key: "ws-1",
        workspace_state: "ready",
        incarnation: "inc-1",
        change_summary: { changed: 2, deleted: 1 },
      },
      {
        address: { workspace_key: "ws-1", root_id: "r1", path: "src" },
        name: "src",
        kind: "directory",
        depth: 1,
        expanded: true,
        contains_changes: true,
      },
      {
        address: { workspace_key: "ws-1", root_id: "r1", path: "src/imports.ts" },
        name: "imports.ts",
        kind: "file",
        depth: 2,
        expanded: false,
        worker_change: "renamed",
        renamed_from: "src/old.ts",
      },
    ];
    const frame: SourceTreeFrame = {
      kind: "tree",
      view_id: "v1",
      intent_revision: "ir1",
      projection_revision: "pr1",
      sections: [
        { kind: "project", start: 0 },
        { kind: "workers", start: 2 },
      ],
      extent: { rows: rows.length, complete: true },
      span: { start: 0, end: rows.length },
      anchor: { root_id: "r1", path: "." },
      ancestors: [],
      rows,
    };

    const model = buildPagedTreeModel(ROOTS, rows.length, [frame], [
      { rootId: "ws-1", dir: ".", naming: "file", createError: null },
    ]);

    const kinds = Array.from({ length: model.length }, (_, i) => model.rowAt(i)?.kind);
    expect(kinds).toEqual(["entry", "entry", "section-gap", "workers-section", "entry", "entry", "entry"]);

    // Worker file does not collide with project file at same rootId/path.
    expect(model.indexOfEntry("r1", "src/imports.ts", false, "ws-1")).toBe(6);
    expect(model.indexOfEntry("r1", "src/imports.ts", false)).toBe(-1);

    // Sticky ancestor chain for worker file stays strictly inside Workers section.
    const chain = model.chainAt(6);
    expect(chain.map((a) => a.entry.name)).toEqual(["Audit imports", "src"]);
    expect(model.chainAt(3)).toEqual([]); // workers-section heading has empty chain
  });

  it("keeps each worker's scratch below that worker", () => {
    const worker = (key: string): SourceTreeRow => ({ address: { workspace_key: key, root_id: key, path: "." }, name: key, kind: "workspace",
      depth: 0, expanded: true, workspace_key: key, workspace_state: "none" });
    const folder = (root: string): SourceTreeRow => ({ address: { root_id: root, path: "." }, name: "@scratch", kind: "directory", depth: 1, expanded: true });
    const file = (root: string): SourceTreeRow => ({ address: { root_id: root, path: "report.md" }, name: "report.md", kind: "file", depth: 2, expanded: false });
    const rows = [worker("first"), folder("s1"), file("s1"), worker("second"), folder("s2"), file("s2")];
    const model = buildPagedTreeModel(
      [{ id: "s1", label: "@scratch (first)", workspace_key: "first" }, { id: "s2", label: "@scratch (second)", workspace_key: "second" }],
      rows.length,
      [{ kind: "tree", view_id: "v1", intent_revision: "ir1", projection_revision: "pr1", sections: [{ kind: "workers", start: 0 }],
        extent: { rows: rows.length, complete: true }, span: { start: 0, end: rows.length }, anchor: rows[0]!.address, ancestors: [], rows }],
      [],
    );
    for (const [root, name] of [["s1", "first"], ["s2", "second"]] as const) {
      const at = model.indexOfEntry(root, "report.md", false);
      expect(model.chainAt(at).map(({ entry }) => entry.name)).toEqual([name, "@scratch"]);
    }
  });
});

describe("FilesTree Workers section UI", () => {
  beforeEach(() => {
    clearWorkerWorkspacesForTests();
  });

  it.each([
    { change: "jobless replacement", update: { preparation: 2, incarnation: "replacement" }, keep: false },
    { change: "changed summary", update: { change_summary: { changed: 0, deleted: 0 } }, keep: false },
    { change: "unavailable changes", update: { changes_unavailable: true }, keep: false },
    { change: "joining job", update: { binding_job_id: "joined" }, keep: true },
  ])("checks painted rows and cached file facts across a $change", async ({ update, keep }) => {
    const first = workerDescriptor({ binding_job_id: undefined, change_summary: { changed: 1, deleted: 0 } });
    const file = { workspace_key: first.workspace_key, root_id: "r1", path: "edit.ts" };
    const rows: SourceTreeRow[] = [
      { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
      { address: { ...file, root_id: first.workspace_key, path: "." }, name: first.label, kind: "workspace",
        depth: 0, expanded: true, workspace_key: first.workspace_key, workspace_state: "ready", incarnation: first.incarnation },
      { address: file, name: file.path, kind: "file", depth: 1, expanded: false, worker_change: "renamed", renamed_from: "old.ts" },
    ];
    const fixture = createWorkerTreeFixture({
      roots: ROOTS, rows, sections: [{ kind: "project", start: 0 }, { kind: "workers", start: 1 }], worker_workspaces: [first],
    });
    const onOpenFile = vi.fn();
    render(() => (
      <FilesTree projectId="p1" workspaceId="w1" roots={ROOTS} client={fixture.client} chatId="painted"
        activeFile={null} selectedEntry={null} onSelectEntry={vi.fn()} onOpenFile={onOpenFile} createEntry={vi.fn(async () => "x")} />
    ));
    const byPath = () => resolveWorkerBufferFacts("p1", { workspaceKey: file.workspace_key, rootId: file.root_id, path: file.path });
    const button = await screen.findByTestId("files-tree-file");
    expect(byPath().workerRenamedFrom).toBe("old.ts");
    fireEvent.click(button);
    expect(onOpenFile).toHaveBeenCalledOnce();
    const load = fixture.client.getSourceViewRows;
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    fixture.client.getSourceViewRows = async (...args) => {
      await gate;
      return load(...args);
    };
    const replacement = { ...first, ...update };
    fixture.replace(replacement, keep ? rows : [rows[0]!, { ...rows[1]!, incarnation: replacement.incarnation }]);
    try {
      await waitFor(() => expect(workerWorkspaceDescriptor("p1", first.workspace_key)).toEqual(replacement));
      expect(screen.getByTestId("files-tree-file")).toBe(button);
      expect.soft(byPath().workerChangeKnown).toBe(keep ? true : undefined);
      fireEvent.click(button);
      expect.soft(onOpenFile).toHaveBeenCalledOnce();
    } finally {
      release();
    }
    if (keep) {
      await waitFor(() => {
        onOpenFile.mockClear();
        fireEvent.click(screen.getByTestId("files-tree-file"));
        expect(onOpenFile).toHaveBeenCalledWith(expect.objectContaining({ workerId: "joined", workerChange: "renamed" }), "permanent");
      });
      expect(byPath().workerRenamedFrom).toBe("old.ts");
    } else {
      await waitFor(() => expect(screen.queryByTestId("files-tree-file")).toBeNull());
      expect(byPath().workerChangeKnown).toBeUndefined();
    }
  });

  it.each(["none", "cleared", "ready"] as const)("opens the scratch in a worker's row when its project copy is %s", async (state) => {
    const worker = workerDescriptor({ workspace_key: "ws-scratch", state });
    const scratch: SourceChatLocation = {
      id: "loc-scratch", session_id: "chat-1", root_id: "outside", anchor: "data/scratch/w", path: "/data/scratch/w", kind: "folder",
      label: "@scratch (Audit imports)", hidden: false, available: true, workspace_key: worker.workspace_key,
    };
    const row: SourceTreeRow = { address: { workspace_key: worker.workspace_key, root_id: worker.workspace_key, path: "." }, name: worker.label,
      kind: "workspace", depth: 0, expanded: false, workspace_key: worker.workspace_key, workspace_state: state, incarnation: worker.incarnation };
    const project: SourceTreeRow = { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true };
    const fixture = createWorkerTreeFixture({
      roots: ROOTS, rows: [project, row], sections: [{ kind: "project", start: 0 }, { kind: "workers", start: 1 }],
      worker_workspaces: [worker], outside_locations: [scratch],
    });
    const restore = vi.fn(async () => { throw new Error("offline"); });
    const client = Object.assign(fixture.client, { restoreWorkerWorkspace: restore });
    render(() => (
      <FilesTree projectId="p1" workspaceId="w1" roots={ROOTS} client={client} chatId="chat-1"
        activeFile={null} selectedEntry={null} onSelectEntry={vi.fn()} onOpenFile={vi.fn()} createEntry={vi.fn(async () => "x")} />
    ));
    const label = await screen.findByTestId("files-tree-workspace-label");
    expect(label.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByTestId("files-tree-workspace-state")).toBeNull();
    expect(screen.queryByTestId("files-tree-workspace-restore") !== null).toBe(state === "cleared");

    fireEvent.click(label);
    await waitFor(() => expect(client.applySourceViewIntent).toHaveBeenCalledWith("p1", "view-1", expect.objectContaining({
      command: { kind: "disclose", disclosures: [expect.objectContaining({ address: row.address, open: true })] },
    })));
    expect(restore).not.toHaveBeenCalled();

    fireEvent.keyDown(label, { key: "Enter" });
    expect(restore).toHaveBeenCalledTimes(state === "cleared" ? 1 : 0);
  });

  it("renders Workers section, lifecycle states, change marks, and runs Restore flow", async () => {
    const readyWs = workerDescriptor({
      workspace_key: "ws-ready",
      binding_job_id: "job-ready",
      label: "Audit imports",
      worker_name: "Audit imports",
      state: "ready",
      incarnation: "inc-1",
      change_summary: { changed: 2, deleted: 1 },
    });
    const clearedWs = workerDescriptor({
      workspace_key: "ws-cleared",
      binding_job_id: "job-cleared",
      label: "Update parser",
      worker_name: "Update parser",
      state: "cleared",
    });
    const recoveringWs = workerDescriptor({
      workspace_key: "ws-rec",
      binding_job_id: "job-rec",
      label: "Fix lint",
      worker_name: "Fix lint",
      state: "recovering",
    });
    const unavailWs = workerDescriptor({
      workspace_key: "ws-vol",
      binding_job_id: "job-vol",
      label: "External drive",
      worker_name: "External drive",
      state: "volume_unavailable",
    });

    const rows: SourceTreeRow[] = [
      { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
      {
        address: { workspace_key: "ws-ready", root_id: "ws-ready", path: "." },
        name: "Audit imports",
        kind: "workspace",
        depth: 0,
        expanded: true,
        workspace_key: "ws-ready",
        workspace_state: "ready",
        incarnation: "inc-1",
        change_summary: { changed: 2, deleted: 1 },
      },
      {
        address: { workspace_key: "ws-ready", root_id: "r1", path: "src" },
        name: "src",
        kind: "directory",
        depth: 1,
        expanded: true,
        contains_changes: true,
      },
      {
        address: { workspace_key: "ws-ready", root_id: "r1", path: "src/imports.ts" },
        name: "imports.ts",
        kind: "file",
        depth: 2,
        expanded: false,
        worker_change: "renamed",
        renamed_from: "src/old.ts",
      },
      {
        address: { workspace_key: "ws-cleared", root_id: "ws-cleared", path: "." },
        name: "Update parser",
        kind: "workspace",
        depth: 0,
        expanded: false,
        workspace_key: "ws-cleared",
        workspace_state: "cleared",
      },
      {
        address: { workspace_key: "ws-rec", root_id: "ws-rec", path: "." },
        name: "Fix lint",
        kind: "workspace",
        depth: 0,
        expanded: false,
        workspace_key: "ws-rec",
        workspace_state: "recovering",
      },
      {
        address: { workspace_key: "ws-vol", root_id: "ws-vol", path: "." },
        name: "External drive",
        kind: "workspace",
        depth: 0,
        expanded: false,
        workspace_key: "ws-vol",
        workspace_state: "volume_unavailable",
      },
    ];

    const fixture = createWorkerTreeFixture({
      roots: ROOTS,
      rows,
      sections: [
        { kind: "project", start: 0 },
        { kind: "workers", start: 1 },
      ],
      worker_workspaces: [readyWs, clearedWs, recoveringWs, unavailWs],
    });

    const restoreSpy = vi.fn(async (): Promise<RestoreWorkerWorkspaceResponse> => ({
      descriptor: { ...clearedWs, state: "ready", incarnation: "inc-restored" },
      restored: true,
      incarnation: "inc-restored",
      unavailable_files: ["assets/logo.bin"],
      substituted_files: ["data/base.bin", "data/extra.bin"],
    }));

    const client = Object.assign(fixture.client, { restoreWorkerWorkspace: restoreSpy });
    const onOpenFile = vi.fn();
    const onOpenFromTree = vi.fn();

    render(() => (
      <FilesTree
        projectId="p1"
        workspaceId="w1"
        roots={ROOTS}
        client={client}
        chatId="chat-1"
        activeFile={null}
        selectedEntry={null}
        onSelectEntry={vi.fn()}
        onOpenFile={onOpenFile}
        onOpenWorker={onOpenFromTree}
        createEntry={vi.fn(async () => "x")}
      />
    ));

    // Workers section heading renders.
    const heading = await screen.findByTestId("files-tree-workers-section");
    expect(heading.textContent).toContain("Workers");

    // CreateSourceView intent included include_workers: true.
    expect(fixture.createdIntents[0]?.include_workers).toBe(true);

    // Ready row shows single highest-priority change summary segment ("2 changed") with full summary in data-tip.
    const changedEl = screen.getByTestId("files-tree-workspace-changed-count");
    expect(changedEl.textContent).toBe("2 changed");
    expect(changedEl.getAttribute("data-tip")).toBe("2 changed · 1 deleted");
    expect(screen.queryByTestId("files-tree-workspace-deleted-count")).toBeNull();

    // Change marks on worker folder & renamed file with accessible label.
    expect(screen.getByTestId("files-tree-worker-contains-changes")).toBeTruthy();
    const changeDot = screen.getByTestId("files-tree-worker-change");
    expect(changeDot.getAttribute("data-worker-change")).toBe("renamed");
    expect(changeDot.getAttribute("data-tip")).toBe("Renamed from src/old.ts");

    const fileBtn = screen.getByTestId("files-tree-file");
    expect(fileBtn.getAttribute("aria-label")).toBe("imports.ts, renamed from src/old.ts");
    fireEvent.click(fileBtn);
    expect(onOpenFile).toHaveBeenCalledWith(
      expect.objectContaining({
        rootId: "r1",
        path: "src/imports.ts",
        workspaceKey: "ws-ready",
        incarnation: "inc-1",
        workerLabel: "Audit imports",
        workerChange: "renamed",
        renamedFrom: "src/old.ts",
      }),
      "permanent",
    );

    // States without a button show a short word with the full phrase in data-tip. States with a
    // button (cleared, volume_unavailable) show only the button; the full phrase stays in the
    // accessible name and data-tip.
    const recoveringMeta = screen.getByText("Recovering");
    expect(recoveringMeta.getAttribute("data-tip")).toBe("Recovering workspace");
    expect(screen.queryByText("Cleared")).toBeNull();
    expect(screen.queryByText("Not connected")).toBeNull();
    const restoreBtn = screen.getByTestId("files-tree-workspace-restore");
    expect(restoreBtn.getAttribute("data-tip")).toBe("Cleared to save space");
    const retryBtn = screen.getByTestId("files-tree-workspace-retry");
    expect(retryBtn.getAttribute("data-tip")).toBe("Drive not connected");

    // Clicking Restore calls the worker restore endpoint with chatId + workspaceKey.
    fireEvent.click(restoreBtn);
    await waitFor(() => expect(restoreSpy).toHaveBeenCalledWith("chat-1", "ws-cleared"));
  });

  it("replays saved per-chat worker disclosures and invalidates disclosed worker trees on worker source events", async () => {
    localStorage.clear();
    const readyWs = workerDescriptor({
      workspace_key: "ws-replay",
      binding_job_id: "job-replay",
      label: "Audit imports",
      worker_name: "Audit imports",
      state: "ready",
      incarnation: "inc-1",
    });
    saveWorkerTreeDisclosures("w1", "chat-replay", [
      { address: { workspace_key: "ws-replay", root_id: "ws-replay", path: "." }, open: true, recursive: false },
    ]);

    const rows: SourceTreeRow[] = [
      { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
      {
        address: { workspace_key: "ws-replay", root_id: "ws-replay", path: "." },
        name: "Audit imports",
        kind: "workspace",
        depth: 0,
        expanded: true,
        workspace_key: "ws-replay",
        workspace_state: "ready",
        incarnation: "inc-1",
      },
    ];
    const fixture = createWorkerTreeFixture({
      roots: ROOTS,
      rows,
      sections: [
        { kind: "project", start: 0 },
        { kind: "workers", start: 1 },
      ],
      worker_workspaces: [readyWs],
    });
    let currentRev = "pr-1";
    let currentDisclosures: NonNullable<SourceTreeIntent["disclosures"]> = [];
    const buildView = (): SourceTreeView => ({
      kind: "tree",
      id: "view-1",
      workspace_id: "w1",
      roots: ROOTS,
      outside_locations: [],
      worker_workspaces: [readyWs],
      intent: { include_workers: true, disclosures: currentDisclosures },
      state: "ready",
      intent_revision: currentDisclosures.length ? "ir-2" : "ir-1",
      projection_revision: currentRev,
      expires_at: new Date(Date.now() + 60_000).toISOString(),
      extent: { rows: rows.length, complete: true },
      loading_directories: 0,
    });
    vi.mocked(fixture.client.getSourceView).mockImplementation(async () => buildView());
    vi.mocked(fixture.client.createSourcePresentation).mockImplementation(async () => ({
      id: `pres-${currentRev}`,
      view: buildView(),
    }));
    vi.mocked(fixture.client.getSourceViewRows).mockImplementation(async (_project, id, query) => {
      const start = query.offset ?? 0;
      const end = Math.min(rows.length, start + (query.limit ?? 200));
      const view = buildView();
      return {
        kind: "tree",
        view_id: id,
        intent_revision: view.intent_revision,
        projection_revision: view.projection_revision,
        sections: [
          { kind: "project", start: 0 },
          { kind: "workers", start: 1 },
        ],
        extent: view.extent,
        span: { start, end },
        anchor: rows[start]?.address ?? { root_id: "r1", path: "." },
        rows: rows.slice(start, end),
        ancestors: [],
      };
    });
    // Simulate applySourceViewIntent persisting the replayed disclosure on viewState.
    vi.mocked(fixture.client.applySourceViewIntent).mockImplementation(async (_project, _id, req) => {
      if (req.kind === "tree" && req.command.kind === "disclose") {
        currentDisclosures = req.command.disclosures;
      }
      return buildView();
    });

    render(() => (
      <FilesTree
        projectId="p1"
        workspaceId="w1"
        roots={ROOTS}
        client={fixture.client}
        chatId="chat-replay"
        activeFile={null}
        selectedEntry={null}
        onSelectEntry={vi.fn()}
        onOpenFile={vi.fn()}
        createEntry={vi.fn(async () => "x")}
      />
    ));

    // Replayed saved worker disclosure triggers applySourceViewIntent.
    await waitFor(() => expect(fixture.client.applySourceViewIntent).toHaveBeenCalled());
    await waitFor(() => expect(screen.getByText("Audit imports")).toBeTruthy());

    // An event for an unrelated worker must not trigger a view refresh.
    const getCallsAfterReplay = vi.mocked(fixture.client.getSourceView).mock.calls.length;
    const rowCallsAfterReplay = vi.mocked(fixture.client.getSourceViewRows).mock.calls.length;
    applySourceChangesEvent({
      project_id: "p1",
      workspace_id: "ws-other",
      workspace_kind: "worker",
      resync: false,
      changes: [{
        op: "write",
        root_id: "r1",
        path: "src/unrelated.ts",
        worker_id: "job-other",
        origin: "agent",
        changed_at: "2026-01-01T00:00:00Z",
      }],
    });
    await Promise.resolve();
    await Promise.resolve();
    expect(vi.mocked(fixture.client.getSourceView).mock.calls.length).toBe(getCallsAfterReplay);
    expect(screen.queryByText("imports.ts")).toBeNull();

    // Firing a worker-kind source event for the disclosed binding invalidates the view
    // and loads the updated worker rows.
    rows.push({
      address: { workspace_key: "ws-replay", root_id: "ws-replay", path: "src/imports.ts" },
      name: "imports.ts",
      kind: "file",
      depth: 1,
      expanded: false,
      workspace_key: "ws-replay",
      workspace_state: "ready",
      incarnation: "inc-1",
    });
    currentRev = "pr-2";
    applySourceChangesEvent({
      project_id: "p1",
      workspace_id: "ws-replay",
      workspace_kind: "worker",
      resync: false,
      changes: [{
        op: "write",
        root_id: "r1",
        path: "src/imports.ts",
        worker_id: "job-replay",
        origin: "agent",
        changed_at: "2026-01-01T00:00:00Z",
      }],
    });
    await waitFor(() => expect(vi.mocked(fixture.client.getSourceView).mock.calls.length).toBeGreaterThan(getCallsAfterReplay));
    await waitFor(() => expect(vi.mocked(fixture.client.getSourceViewRows).mock.calls.length).toBeGreaterThan(rowCallsAfterReplay));
    await waitFor(() => expect(screen.getByText("imports.ts")).toBeTruthy());
    localStorage.clear();
  });

  it("tracks saved worker disclosures per worker until host-accepted, reports errors, and keeps user-closed folders closed", async () => {
    localStorage.clear();
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    try {
    const wsA = workerDescriptor({
      workspace_key: "ws-a",
      binding_job_id: "job-a",
      label: "Worker A",
      worker_name: "Worker A",
      state: "ready",
      incarnation: "inc-a1",
    });
    const wsBPreparing = workerDescriptor({
      workspace_key: "ws-b",
      binding_job_id: "job-b",
      label: "Worker B",
      worker_name: "Worker B",
      state: "preparing",
      incarnation: undefined,
    });
    const wsBReady = workerDescriptor({
      workspace_key: "ws-b",
      binding_job_id: "job-b",
      label: "Worker B",
      worker_name: "Worker B",
      state: "ready",
      incarnation: "inc-b1",
    });

    saveWorkerTreeDisclosures("w1", "chat-per-worker", [
      { address: { workspace_key: "ws-a", root_id: "ws-a", path: "." }, open: true, recursive: false },
      { address: { workspace_key: "ws-b", root_id: "ws-b", path: "." }, open: true, recursive: false },
    ]);

    const rows: SourceTreeRow[] = [
      { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
    ];
    let currentWorkers: WorkerWorkspaceDescriptor[] = [wsA, wsBPreparing];
    let currentDisclosures: NonNullable<SourceTreeIntent["disclosures"]> = [];
    const fixture = createWorkerTreeFixture({
      roots: ROOTS,
      rows,
      sections: [{ kind: "project", start: 0 }],
      worker_workspaces: currentWorkers,
    });

    let rev = 1;
    const makeTreeView = (): SourceTreeView => ({
      kind: "tree",
      id: "view-1",
      workspace_id: "w1",
      roots: ROOTS,
      outside_locations: [],
      worker_workspaces: currentWorkers,
      intent: { include_workers: true, chat_id: "chat-per-worker", disclosures: currentDisclosures },
      state: "ready",
      intent_revision: `ir-${rev}`,
      projection_revision: `pr-${rev}`,
      expires_at: new Date(Date.now() + 60_000).toISOString(),
      extent: { rows: rows.length, complete: true },
      loading_directories: 0,
    });
    vi.mocked(fixture.client.createSourceView).mockImplementation(async (_p, req) => {
      if (req.kind !== "tree") throw new Error("expected tree");
      currentDisclosures = req.intent.disclosures ?? [];
      return makeTreeView();
    });
    vi.mocked(fixture.client.getSourceView).mockImplementation(async () => makeTreeView());

    const replayedWorkspaces: string[] = [];
    let failFirstA = true;
    vi.mocked(fixture.client.applySourceViewIntent).mockImplementation(async (_project, _id, req) => {
      if (req.kind === "tree" && req.command.kind === "disclose") {
        const keys = req.command.disclosures.map((d) => d.address.workspace_key ?? "");
        if (failFirstA && keys.includes("ws-a")) {
          failFirstA = false;
          throw new Error("transient host failure");
        }
        replayedWorkspaces.push(...keys);
        currentDisclosures = [...(currentDisclosures ?? []), ...req.command.disclosures];
        rev += 1;
      }
      return makeTreeView();
    });

    render(() => (
      <FilesTree
        projectId="p1"
        workspaceId="w1"
        roots={ROOTS}
        client={fixture.client}
        chatId="chat-per-worker"
        activeFile={null}
        selectedEntry={null}
        onSelectEntry={vi.fn()}
        onOpenFile={vi.fn()}
        createEntry={vi.fn(async () => "x")}
      />
    ));

    // First replay for ws-a fails and must report the error rather than swallowing it.
    await waitFor(() => expect(notices.index().size).toBeGreaterThan(0));
    expect(replayedWorkspaces).toEqual([]);

    // Next update: ws-b becomes ready; BOTH ws-a (unaccepted after error) and ws-b (newly ready) replay.
    currentWorkers = [wsA, wsBReady];
    rev += 1;
    requestWorkerWorkspacesRefresh();
    await waitFor(() => {
      expect(replayedWorkspaces).toContain("ws-a");
      expect(replayedWorkspaces).toContain("ws-b");
    });

    // Once accepted, closing ws-a must stay closed on later updates.
    const countAfterAccept = replayedWorkspaces.length;
    currentDisclosures = currentDisclosures.filter((d) => d.address.workspace_key !== "ws-a");
    rev += 1;
    requestWorkerWorkspacesRefresh();
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
    expect(replayedWorkspaces.length).toBe(countAfterAccept);
    } finally {
      registerNoticePublisher(null);
      localStorage.clear();
    }
  });

  it("passes worker selection, open, and row menu through FilesNavigationPane without outside-root translation", async () => {
    const readyWs = workerDescriptor({
      workspace_key: "ws-nav",
      binding_job_id: "job-nav",
      label: "Audit imports",
      worker_name: "Audit imports",
      state: "ready",
      incarnation: "inc-1",
    });
    const rows: SourceTreeRow[] = [
      { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
      {
        address: { workspace_key: "ws-nav", root_id: "ws-nav", path: "." },
        name: "Audit imports",
        kind: "workspace",
        depth: 0,
        expanded: true,
        workspace_key: "ws-nav",
        workspace_state: "ready",
        incarnation: "inc-1",
        change_summary: { changed: 0, deleted: 2 },
      },
      {
        address: { workspace_key: "ws-nav", root_id: "r1", path: "src/imports.ts" },
        name: "imports.ts",
        kind: "file",
        depth: 1,
        expanded: false,
        worker_change: "changed",
      },
    ];
    const fixture = createWorkerTreeFixture({
      roots: ROOTS,
      rows,
      sections: [
        { kind: "project", start: 0 },
        { kind: "workers", start: 1 },
      ],
      worker_workspaces: [readyWs],
    });
    const client = stubClient({
      createSourceView: fixture.client.createSourceView,
      getSourceView: fixture.client.getSourceView,
      releaseSourceView: fixture.client.releaseSourceView,
      createSourcePresentation: fixture.client.createSourcePresentation,
      releaseSourcePresentation: fixture.client.releaseSourcePresentation,
      getSourceViewRows: fixture.client.getSourceViewRows,
      applySourceViewIntent: fixture.client.applySourceViewIntent,
      locateSourceView: fixture.client.locateSourceView,
      replaceSourceViewportInterest: fixture.client.replaceSourceViewportInterest,
      releaseSourceViewportInterest: fixture.client.releaseSourceViewportInterest,
      listProjectSourcePins: vi.fn(async () => ({ pins: [] })),
      listSourceOperations: vi.fn(async () => ({ operations: [] })),
    });
    const appStore = createAppStore();
    const lifecycleHooks = (): LifecycleHooks => ({
      guardDirtyUnderPath: async () => "cancel",
      confirmChange: () => {},
      rootLabelFor: (rootId) => rootId,
    });
    const history = createSourceHistoryCommands({
      client: () => null,
      projectId: () => "p1",
      sourceSessionId: () => undefined,
      lifecycleHooks,
    });
    const onOpenFile = vi.fn();
    const onRowMenu = vi.fn();
    const onOpenWorker = vi.fn();

    render(() => (
      <FilesNavigationPane
        projectId="p1"
        appStore={appStore}
        client={client}
        paneMode="files"
        hidden={false}
        style={undefined}
        history={history}
        lifecycleHooks={lifecycleHooks}
        walkInitialFile={null}
        summarySelection={briefingSelectionForBuffer(null, null, undefined)}
        onOpenSummaryLocation={vi.fn()}
        onOpenReviewFile={vi.fn()}
        workspaceId="w1"
        roots={ROOTS}
        chatId="chat-nav"
        navigationRevision={1}
        publishedTreeFile={{ rootId: "r1", path: "src/imports.ts", workspaceKey: "ws-nav" }}
        displayedTreeFile={{ rootId: "r1", path: "src/imports.ts", workspaceKey: "ws-nav" }}
        explicitTreeReveal={null}
        scopeMarksVersion={0}
        selectedEntry={{ rootId: "r1", path: "src/imports.ts", kind: "file", workspaceKey: "ws-nav" }}
        onSelectEntry={vi.fn()}
        onOpenFile={onOpenFile}
        onRevertFile={vi.fn()}
        onRowMenu={onRowMenu}
        onOpenWorker={onOpenWorker}
        createEntry={vi.fn(async () => "x")}
      />
    ));

    const fileBtn = await screen.findByTestId("files-tree-file");
    fireEvent.click(fileBtn);
    expect(onOpenFile).toHaveBeenCalledWith(
      expect.objectContaining({ rootId: "r1", path: "src/imports.ts", workspaceKey: "ws-nav" }),
      "permanent",
    );

    fireEvent.click(screen.getByTestId("files-tree-workspace-deleted-count"));
    expect(onOpenWorker).toHaveBeenCalledWith("job-nav");

    fireEvent.mouseOver(fileBtn);
    const moreBtn = await screen.findByTestId("files-tree-more-actions");
    fireEvent.click(moreBtn);
    expect(onRowMenu).toHaveBeenCalledWith(
      expect.anything(),
      expect.objectContaining({ surface: "tree-row", workspaceKey: "ws-nav", rootId: "r1", path: "src/imports.ts" }),
    );
  });

  afterEach(() => {
    resetOpenFilesSurfaceForTests();
    clearFilesStoresForTests();
    clearWorkerWorkspacesForTests();
  });

  function renderRestoreReaders(clearedWs: WorkerWorkspaceDescriptor, restoreSpy: () => Promise<RestoreWorkerWorkspaceResponse>) {
    clearFilesStoresForTests();
    const rows: SourceTreeRow[] = [
      { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
      {
        address: { workspace_key: "ws-single-flight", root_id: "ws-single-flight", path: "." },
        name: "Update parser",
        kind: "workspace",
        depth: 0,
        expanded: false,
        workspace_key: "ws-single-flight",
        workspace_state: "cleared",
      },
    ];
    const fixture = createWorkerTreeFixture({
      roots: ROOTS,
      rows,
      sections: [
        { kind: "project", start: 0 },
        { kind: "workers", start: 1 },
      ],
      worker_workspaces: [clearedWs],
    });

    const client = stubClient({
      createSourceView: fixture.client.createSourceView,
      getSourceView: fixture.client.getSourceView,
      releaseSourceView: fixture.client.releaseSourceView,
      createSourcePresentation: fixture.client.createSourcePresentation,
      releaseSourcePresentation: fixture.client.releaseSourcePresentation,
      getSourceViewRows: fixture.client.getSourceViewRows,
      applySourceViewIntent: fixture.client.applySourceViewIntent,
      locateSourceView: fixture.client.locateSourceView,
      replaceSourceViewportInterest: fixture.client.replaceSourceViewportInterest,
      releaseSourceViewportInterest: fixture.client.releaseSourceViewportInterest,
      restoreWorkerWorkspace: restoreSpy,
    });

    const bufKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "app",
      path: "src/parser.ts",
      intent: "permanent",
      workspaceKey: "ws-single-flight",
      incarnation: "inc-1",
      workerLabel: "Update parser",
      jobId: "job-sf",
    });
    applyProjectSourceLoadFailure(
      "p1",
      bufKey,
      new LycaonApiError("cleared", 410, "worker_workspace_cleared", { details: { restorable: true } }),
    );
    const buf = projectFilesState("p1").byKey[bufKey];
    if (!buf) throw new Error("missing worker buffer");

    const onOpenFromTree = vi.fn();
    const onOpenWorker = vi.fn();
    const onReload = vi.fn();

    render(() => (
      <div>
        <FilesTree
          projectId="p1"
          workspaceId="w1"
          roots={ROOTS}
          client={client}
          chatId="chat-sf"
          activeFile={null}
          selectedEntry={null}
          onSelectEntry={vi.fn()}
          onOpenFile={vi.fn()}
          onOpenWorker={onOpenFromTree}
          createEntry={vi.fn(async () => "x")}
        />
        <WorkerDocumentBanner
          projectId="p1"
          sessionId="chat-sf"
          client={client}
          buffer={projectFilesState("p1").byKey[bufKey] ?? buf}
          roots={ROOTS}
          onOpenWorker={onOpenWorker}
          onReload={onReload}
        />
      </div>
    ));

    return { client, bufKey, onOpenWorker, onOpenFromTree, onReload };
  }

  function pendingRestore() {
    let resolve!: (value: RestoreWorkerWorkspaceResponse) => void;
    let reject!: (reason: Error) => void;
    const promise = new Promise<RestoreWorkerWorkspaceResponse>((accept, fail) => {
      resolve = accept;
      reject = fail;
    });
    return { promise, resolve, reject };
  }

  const cleared = workerDescriptor({
    workspace_key: "ws-single-flight", binding_job_id: undefined, incarnation: undefined,
    label: "Update parser", worker_name: "Update parser", state: "cleared",
  });

  it.each(["success", "error"])("ignores late %s when the tree restores another jobless preparation after the banner", async (outcome) => {
    const old = pendingRestore();
    const next = pendingRestore();
    const restore = vi.fn(() => next.promise).mockImplementationOnce(() => old.promise);
    const { client, bufKey, onReload } = renderRestoreReaders(cleared, restore);
    await screen.findByTestId("files-tree-workspace-restore");
    fireEvent.click(screen.getByTestId("files-editor-worker-restore"));
    const key = cleared.workspace_key;
    const previous = restoreWorkerWorkspace(client, "p1", "chat-sf", key);
    expect(restore).toHaveBeenCalledOnce();

    const replacement = { ...cleared, preparation: 2 };
    recordWorkerWorkspaces("p1", [replacement]);
    fireEvent.click(await screen.findByTestId("files-tree-workspace-restore"));
    expect(restore).toHaveBeenCalledTimes(2);
    const active = restoreWorkerWorkspace(client, "p1", "chat-sf", key);
    const answer = (descriptor: WorkerWorkspaceDescriptor, incarnation: string): RestoreWorkerWorkspaceResponse => ({
      descriptor: { ...descriptor, incarnation, state: "ready" },
      restored: true, incarnation, unavailable_files: [incarnation], substituted_files: [],
    });
    if (outcome === "success") old.resolve(answer(cleared, "obsolete"));
    else old.reject(new Error("obsolete"));
    await expect(previous).rejects.toBeDefined();
    expect(onReload).not.toHaveBeenCalled();
    expect(projectFilesState("p1").byKey[bufKey]?.incarnation).toBe("inc-1");
    expect(workerWorkspaceDescriptor("p1", key)).toEqual(replacement);
    expect(workerRestoreState("p1", key)).toEqual({ restoring: true, report: null, error: null });
    expect(restoreWorkerWorkspace(client, "p1", "chat-sf", key)).toBe(active);

    next.resolve(answer(replacement, "current"));
    await active;
    expect(workerWorkspaceDescriptor("p1", key)?.incarnation).toBe("current");
    expect(workerRestoreState("p1", key).report?.unavailableFiles).toEqual(["current"]);
    recordWorkerWorkspaces("p1", [{ ...replacement, preparation: 3 }]);
    expect(workerRestoreState("p1", key).report).toBeNull();
  });

  it.each(["success", "error"])("ignores a late %s after another reader opened a newer folder", async (outcome) => {
    const old = pendingRestore();
    const { client, bufKey, onReload } = renderRestoreReaders(cleared, () => old.promise);
    await screen.findByTestId("files-tree-workspace-restore");
    fireEvent.click(screen.getByTestId("files-editor-worker-restore"));
    const key = cleared.workspace_key;
    const previous = restoreWorkerWorkspace(client, "p1", "chat-sf", key);
    const current = { ...cleared, state: "ready" as const, incarnation: "newer" };
    recordWorkerWorkspaces("p1", [current]);
    if (outcome === "success") old.resolve({
      descriptor: { ...current, incarnation: "older", roots: [] },
      restored: true, incarnation: "older", unavailable_files: ["old"], substituted_files: [],
    });
    else old.reject(new Error("obsolete"));
    await expect(previous).rejects.toMatchObject({ name: "AbortError" });
    expect(onReload).not.toHaveBeenCalled();
    expect(projectFilesState("p1").byKey[bufKey]?.incarnation).toBe("inc-1");
    expect(workerWorkspaceDescriptor("p1", key)).toEqual(current);
    expect(workerRestoreState("p1", key)).toEqual({ restoring: false, report: null, error: null });
  });

  it("keeps the restore report when the tree observes the same opening before delivery", async () => {
    const opening = pendingRestore();
    recordWorkerWorkspaces("p1", [cleared]);
    const client = stubClient({ restoreWorkerWorkspace: () => opening.promise });
    const key = cleared.workspace_key;
    const result = restoreWorkerWorkspace(client, "p1", "chat-sf", key);
    const opened = { ...cleared, state: "ready" as const, incarnation: "opened", binding_job_id: "joined" };
    recordWorkerWorkspaces("p1", [opened]);
    opening.resolve({
      descriptor: { ...opened, binding_job_id: undefined, roots: [] },
      restored: true, incarnation: "opened", unavailable_files: ["missing"], substituted_files: [],
    });
    expect((await result).descriptor).toEqual(opened);
    expect(workerWorkspaceDescriptor("p1", key)).toEqual(opened);
    recordWorkerWorkspaces("p1", [{ ...opened, incarnation: "next" }]);
    expect(workerRestoreState("p1", key).report?.unavailableFiles).toEqual(["missing"]);
  });

  it("rejects an answer from a different preparation before the tree refreshes", async () => {
    recordWorkerWorkspaces("p1", [cleared]);
    const client = stubClient({
      restoreWorkerWorkspace: async () => ({
        descriptor: { ...cleared, preparation: 2, state: "ready", incarnation: "other" },
        restored: true, incarnation: "other", unavailable_files: ["old"], substituted_files: [],
      }),
    });
    const key = cleared.workspace_key;
    await expect(restoreWorkerWorkspace(client, "p1", "chat-sf", key)).rejects.toMatchObject({ name: "AbortError" });
    expect(workerWorkspaceDescriptor("p1", key)).toEqual(cleared);
    expect(workerRestoreState("p1", key)).toEqual({ restoring: false, report: null, error: null });
  });

  it("shares one in-flight Restore across quick double press and tree row + document banner, and links Restore report counts to worker detail", async () => {
    const clearedWs = { ...cleared, binding_job_id: "previous-job" };
    const { promise, resolve: resolveRestore } = pendingRestore();
    const restoreSpy = vi.fn(() => promise);
    const { client, onOpenWorker, onOpenFromTree } = renderRestoreReaders(clearedWs, restoreSpy);
    const treeRestoreBtn = await screen.findByTestId("files-tree-workspace-restore");
    const bannerRestoreBtn = screen.getByTestId("files-editor-worker-restore");

    // Quick double press on the tree row + pressing the document banner sends only one Restore request.
    fireEvent.click(treeRestoreBtn);
    fireEvent.click(treeRestoreBtn);
    fireEvent.click(bannerRestoreBtn);
    expect(restoreSpy).toHaveBeenCalledTimes(1);

    // Banner reflects the same in-flight Restore (hides its Restore button and shows "Restoring…").
    await waitFor(() => {
      expect(screen.getByTestId("files-editor-worker-cleared").textContent).toContain("Restoring…");
      expect(screen.queryByTestId("files-editor-worker-restore")).toBeNull();
    });
    recordWorkerWorkspaces("p1", [{ ...clearedWs, binding_job_id: "job-sf" }]);
    const joinedPromise = restoreWorkerWorkspace(client, "p1", "chat-sf", "ws-single-flight");
    expect(restoreSpy).toHaveBeenCalledTimes(1);

    // Resolve Restore with unavailable + substituted file counts and verify both surfaces link to worker detail.
    resolveRestore({
      descriptor: { ...clearedWs, state: "ready", incarnation: "inc-2" },
      restored: true,
      incarnation: "inc-2",
      unavailable_files: ["assets/logo.bin"],
      substituted_files: ["data/base.bin", "data/extra.bin"],
    });
    await joinedPromise;

    // Tree row shows only the highest-priority restore count in compact form (full copy in data-tip / aria-label).
    const treeUnavail = await screen.findByTestId("files-tree-workspace-restore-unavailable");
    expect(treeUnavail.textContent).toBe("1 not restored");
    expect(treeUnavail.getAttribute("data-tip")).toBe("1 file couldn't be restored");
    expect(screen.queryByTestId("files-tree-workspace-restore-substituted")).toBeNull();
    fireEvent.click(treeUnavail);
    expect(onOpenFromTree).toHaveBeenCalledWith("job-sf");

    // Document banner shows full copy for both restore counts and links to worker detail.
    const bannerUnavail = await screen.findByTestId("files-editor-worker-restore-unavailable");
    const bannerSub = await screen.findByTestId("files-editor-worker-restore-substituted");
    expect(bannerUnavail.textContent).toBe("1 file couldn't be restored");
    expect(bannerSub.textContent).toBe("2 files use the project's current copy");
    fireEvent.click(bannerUnavail);
    fireEvent.click(bannerSub);
    expect(onOpenWorker).toHaveBeenNthCalledWith(1, "job-sf");
    expect(onOpenWorker).toHaveBeenNthCalledWith(2, "job-sf");
  });

  it("opens the worker from the count of files that use the project's copy", async () => {
    const clearedWs = { ...cleared, binding_job_id: "job-sf" };
    const { client, onOpenFromTree } = renderRestoreReaders(clearedWs, async () => ({
      descriptor: { ...clearedWs, state: "ready", incarnation: "inc-2" },
      restored: true, incarnation: "inc-2", unavailable_files: [], substituted_files: ["data/base.bin"],
    }));
    await restoreWorkerWorkspace(client, "p1", "chat-sf", "ws-single-flight");
    fireEvent.click(await screen.findByTestId("files-tree-workspace-restore-substituted"));
    expect(onOpenFromTree).toHaveBeenCalledWith("job-sf");
  });

  it("Show in Files waits for Files to list a worker's workspace before revealing it", () => {
    const openFilesSink = vi.fn();
    registerOpenFilesSurfaceSink(openFilesSink);
    const worker: WorkerTask = {
      label: "Late worker",
      id: "job-late",
      worker_record_id: "rec-late",
      worker_name: "Late worker",
      project_id: "p1",
      parent_session_id: "chat-1",
      agent_type: "implementer",
      status: "running",
      scope: { mode: "write" },
      workspace_kind: "own_folder",
      created_at: "2026-12-01T00:00:00Z",
    };
    const { unmount } = render(() => (
      <WorkerRoundEntryActions worker={worker} round={jobRound(worker)} hasEvidence={false} onOpenEvidence={vi.fn()} />
    ));
    expect(screen.queryByTestId("worker-detail-uses-project-files")).toBeNull();
    fireEvent.click(screen.getByTestId("worker-detail-show-in-files"));
    expect(openFilesSink).toHaveBeenCalledWith({ kind: "stage", projectId: "p1" });
    expect(takeProjectFilesRevealRequest("p1")).toBeNull();

    recordWorkerWorkspaces("p1", [
      workerDescriptor({ workspace_key: "ws-late", worker_record_id: "rec-late", binding_job_id: "job-late" }),
    ]);
    expect(takeProjectFilesRevealRequest("p1")).toEqual({
      projectId: "p1",
      rootId: "ws-late",
      path: ".",
      isDir: true,
      workspaceKey: "ws-late",
    });
    expect(takeProjectFilesRevealRequest("p1")).toBeNull();
    unmount();
  });

  it("a read-scope worker uses project files and Show in Files reveals the primary root", () => {
    const openFilesSink = vi.fn();
    registerOpenFilesSurfaceSink(openFilesSink);
    const worker: WorkerTask = {
      label: "Survey",
      id: "job-shared",
      worker_name: "Survey",
      project_id: "p1",
      parent_session_id: "chat-1",
      agent_type: "explorer",
      status: "running",
      scope: { mode: "read" },
      workspace_kind: "project",
      created_at: "2026-12-01T00:00:00Z",
    };
    const { unmount } = render(() => (
      <WorkerRoundEntryActions
        worker={worker}
        round={jobRound(worker)}
        hasEvidence={false}
        onOpenEvidence={vi.fn()}
        rootRefs={[{ id: "r2", path: "/repo/lib" }, { id: "r1", path: "/repo/app", is_primary: true }]}
      />
    ));
    expect(screen.getByTestId("worker-detail-uses-project-files").textContent).toBe("Uses project files");
    fireEvent.click(screen.getByTestId("worker-detail-show-in-files"));
    expect(openFilesSink).toHaveBeenCalledWith({ kind: "stage", projectId: "p1" });
    expect(takeProjectFilesRevealRequest("p1")).toEqual({ projectId: "p1", rootId: "r1", path: ".", isDir: true });
    unmount();
  });

  it("Show in Files from worker detail selects Files, locates via typed address, discloses ready workspace, and focuses row", async () => {
    const readyWs = workerDescriptor({
      workspace_key: "ws-show",
      worker_record_id: "rec-show",
      binding_job_id: "job-show",
      label: "Audit imports",
      worker_name: "Audit imports",
      state: "ready",
      incarnation: "inc-1",
    });
    recordWorkerWorkspaces("p1", [readyWs]);

    const openFilesSink = vi.fn();
    registerOpenFilesSurfaceSink(openFilesSink);

    const worker: WorkerTask = {
      label: "Audit imports",
      id: "job-show",
      scope: { mode: "write" },
      workspace_kind: "own_folder",
      worker_record_id: "rec-show",
      worker_name: "Audit imports",
      round: 1,
      project_id: "p1",
      parent_session_id: "chat-1",
      child_session_id: "child-1",
      agent_type: "implementer",
      status: "complete",
      brief: "Audit imports",
      created_at: "2026-12-01T00:00:00Z",
    };

    const { unmount } = render(() => (
      <WorkerRoundEntryActions
        worker={worker}
        round={jobRound(worker)}
        hasEvidence={false}
        onOpenEvidence={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("worker-detail-show-in-files"));
    expect(openFilesSink).toHaveBeenCalledWith({ kind: "stage", projectId: "p1" });
    const revealReq = takeProjectFilesRevealRequest("p1");
    expect(revealReq).toEqual({
      projectId: "p1",
      rootId: "ws-show",
      path: ".",
      isDir: true,
      workspaceKey: "ws-show",
    });
    unmount();
    if (!revealReq) return;

    const rows: SourceTreeRow[] = [
      { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
      {
        address: { workspace_key: "ws-show", root_id: "ws-show", path: "." },
        name: "Audit imports",
        kind: "workspace",
        depth: 0,
        expanded: false,
        workspace_key: "ws-show",
        workspace_state: "ready",
        incarnation: "inc-1",
      },
    ];
    const fixture = createWorkerTreeFixture({
      roots: ROOTS,
      rows,
      sections: [
        { kind: "project", start: 0 },
        { kind: "workers", start: 1 },
      ],
      worker_workspaces: [readyWs],
    });
    vi.mocked(fixture.client.applySourceViewIntent).mockImplementation(async (_project, _id, req) => {
      const base = await fixture.client.getSourceView("p1", "view-1");
      if (base.kind === "tree" && req.kind === "tree" && req.command.kind === "disclose") {
        const target = rows[1];
        if (target) rows[1] = { ...target, expanded: true };
        return { ...base, intent: { ...base.intent, disclosures: req.command.disclosures } };
      }
      return base;
    });

    let treeHandle: FilesTreeHandle | undefined;
    render(() => (
      <div class="den-files-tree-scroll-frame">
        <div
          class="den-files-tree-scroll"
          style={{ height: "300px", overflow: "auto" }}
          ref={(element) => {
            Object.defineProperties(element, {
              clientHeight: { configurable: true, value: 300 },
              clientWidth: { configurable: true, value: 240 },
              scrollHeight: {
                configurable: true,
                get: () =>
                  Math.max(
                    300,
                    Number.parseFloat(
                      element.querySelector<HTMLElement>(".den-files-tree-virtual")?.style.height ?? "0",
                    ),
                  ),
              },
            });
          }}
        >
          <FilesTree
            projectId="p1"
            workspaceId="w1"
            roots={ROOTS}
            client={fixture.client}
            chatId="chat-1"
            activeFile={null}
            selectedEntry={null}
            onSelectEntry={vi.fn()}
            onOpenFile={vi.fn()}
            onReady={(handle) => { treeHandle = handle; }}
            createEntry={vi.fn(async () => "x")}
          />
        </div>
        <div data-files-tree-sticky-host />
      </div>
    ));

    await screen.findByTestId("files-tree-workers-section");
    expect(treeHandle).toBeDefined();
    treeHandle?.revealPath(revealReq.rootId, revealReq.path, revealReq.isDir, revealReq.workspaceKey);

    await waitFor(() => {
      expect(fixture.client.applySourceViewIntent).toHaveBeenCalledWith(
        "p1",
        "view-1",
        expect.objectContaining({
          kind: "tree",
          command: expect.objectContaining({
            kind: "disclose",
            disclosures: expect.arrayContaining([
              expect.objectContaining({
                address: { workspace_key: "ws-show", root_id: "ws-show", path: "." },
                open: true,
              }),
            ]),
          }),
        }),
      );
      expect(fixture.client.getSourceViewRows).toHaveBeenCalledWith(
        "p1",
        "view-1",
        expect.objectContaining({
          anchor: { workspace_key: "ws-show", root_id: "ws-show", path: "." },
        }),
        expect.anything(),
      );
      const wsButton = screen.getByTestId("files-tree-workspace-label");
      expect(document.activeElement).toBe(wsButton);
    });
  });

  it("Show in Files on a cleared workspace focuses the row and shows cleared state without starting Restore", async () => {
    const clearedWs = workerDescriptor({
      workspace_key: "ws-show-cleared",
      worker_record_id: "rec-show-cleared",
      binding_job_id: "job-show-cleared",
      label: "Cleared worker",
      worker_name: "Cleared worker",
      state: "cleared",
    });
    recordWorkerWorkspaces("p1", [clearedWs]);

    const openFilesSink = vi.fn();
    registerOpenFilesSurfaceSink(openFilesSink);

    const worker: WorkerTask = {
      label: "Cleared worker",
      id: "job-show-cleared",
      scope: { mode: "write" },
      workspace_kind: "own_folder",
      worker_record_id: "rec-show-cleared",
      worker_name: "Cleared worker",
      round: 1,
      project_id: "p1",
      parent_session_id: "chat-1",
      child_session_id: "child-2",
      agent_type: "implementer",
      status: "complete",
      brief: "Cleared worker",
      created_at: "2026-12-01T00:00:00Z",
    };

    const { unmount } = render(() => (
      <WorkerRoundEntryActions
        worker={worker}
        round={jobRound(worker)}
        hasEvidence={false}
        onOpenEvidence={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("worker-detail-show-in-files"));
    expect(openFilesSink).toHaveBeenCalledWith({ kind: "stage", projectId: "p1" });
    const revealReq = takeProjectFilesRevealRequest("p1");
    expect(revealReq).toEqual({
      projectId: "p1",
      rootId: "ws-show-cleared",
      path: ".",
      isDir: true,
      workspaceKey: "ws-show-cleared",
    });
    unmount();
    if (!revealReq) return;

    const rows: SourceTreeRow[] = [
      { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
      {
        address: { workspace_key: "ws-show-cleared", root_id: "ws-show-cleared", path: "." },
        name: "Cleared worker",
        kind: "workspace",
        depth: 0,
        expanded: false,
        workspace_key: "ws-show-cleared",
        workspace_state: "cleared",
      },
    ];
    const fixture = createWorkerTreeFixture({
      roots: ROOTS,
      rows,
      sections: [
        { kind: "project", start: 0 },
        { kind: "workers", start: 1 },
      ],
      worker_workspaces: [clearedWs],
    });
    const restoreSpy = vi.fn();
    const client = stubClient({
      createSourceView: fixture.client.createSourceView,
      getSourceView: fixture.client.getSourceView,
      releaseSourceView: fixture.client.releaseSourceView,
      createSourcePresentation: fixture.client.createSourcePresentation,
      releaseSourcePresentation: fixture.client.releaseSourcePresentation,
      getSourceViewRows: fixture.client.getSourceViewRows,
      applySourceViewIntent: fixture.client.applySourceViewIntent,
      locateSourceView: fixture.client.locateSourceView,
      replaceSourceViewportInterest: fixture.client.replaceSourceViewportInterest,
      releaseSourceViewportInterest: fixture.client.releaseSourceViewportInterest,
      restoreWorkerWorkspace: restoreSpy,
    });

    let treeHandle: FilesTreeHandle | undefined;
    render(() => (
      <div class="den-files-tree-scroll-frame">
        <div
          class="den-files-tree-scroll"
          style={{ height: "300px", overflow: "auto" }}
          ref={(element) => {
            Object.defineProperties(element, {
              clientHeight: { configurable: true, value: 300 },
              clientWidth: { configurable: true, value: 240 },
              scrollHeight: {
                configurable: true,
                get: () =>
                  Math.max(
                    300,
                    Number.parseFloat(
                      element.querySelector<HTMLElement>(".den-files-tree-virtual")?.style.height ?? "0",
                    ),
                  ),
              },
            });
          }}
        >
          <FilesTree
            projectId="p1"
            workspaceId="w1"
            roots={ROOTS}
            client={client}
            chatId="chat-1"
            activeFile={null}
            selectedEntry={null}
            onSelectEntry={vi.fn()}
            onOpenFile={vi.fn()}
            onReady={(handle) => { treeHandle = handle; }}
            createEntry={vi.fn(async () => "x")}
          />
        </div>
        <div data-files-tree-sticky-host />
      </div>
    ));

    await screen.findByTestId("files-tree-workers-section");
    treeHandle?.revealPath(revealReq.rootId, revealReq.path, revealReq.isDir, revealReq.workspaceKey);

    await waitFor(() => {
      const wsButton = screen.getByTestId("files-tree-workspace-label");
      expect(document.activeElement).toBe(wsButton);
    });
    expect(screen.getByTestId("files-tree-workspace-label").getAttribute("aria-label")).toBe(
      "Cleared worker, Cleared to save space",
    );
    expect(screen.getByTestId("files-tree-workspace-restore").textContent).toBe("Restore");
    expect(screen.queryByTestId("files-tree-workspace-state")).toBeNull();
    expect(fixture.client.applySourceViewIntent).not.toHaveBeenCalled();
    expect(restoreSpy).not.toHaveBeenCalled();
  });

  it("shows 'Workers couldn't be loaded' with 'Try again' on workers_unavailable and clears on recovery", async () => {
    let recovered = false;
    const readyWs = workerDescriptor({
      workspace_key: "ws-recovered",
      binding_job_id: "job-recovered",
      label: "Audit imports",
      worker_name: "Audit imports",
      state: "ready",
      incarnation: "inc-1",
    });
    const unavailableRows: SourceTreeRow[] = [
      { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
    ];
    const recoveredRows: SourceTreeRow[] = [
      { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
      {
        address: { workspace_key: "ws-recovered", root_id: "ws-recovered", path: "." },
        name: "Audit imports",
        kind: "workspace",
        depth: 0,
        expanded: false,
        workspace_key: "ws-recovered",
        workspace_state: "ready",
        incarnation: "inc-1",
      },
    ];
    const currentView = (): SourceTreeView => ({
      kind: "tree",
      id: "view-unavail",
      workspace_id: "w1",
      roots: ROOTS,
      outside_locations: [],
      worker_workspaces: recovered ? [readyWs] : [],
      workers_unavailable: !recovered,
      intent: { include_workers: true },
      state: "ready",
      intent_revision: "ir-1",
      projection_revision: recovered ? "pr-2" : "pr-1",
      expires_at: new Date(Date.now() + 60_000).toISOString(),
      extent: { rows: recovered ? recoveredRows.length : unavailableRows.length, complete: true },
      loading_directories: 0,
    });

    const getSourceView = vi.fn(async () => currentView());
    const client = stubClient({
      createSourceView: vi.fn(async () => currentView()),
      getSourceView,
      releaseSourceView: vi.fn(async () => undefined),
      createSourcePresentation: vi.fn(async () => ({
        id: recovered ? "pres-2" : "pres-1",
        view: currentView(),
      })),
      releaseSourcePresentation: vi.fn(async () => undefined),
      getSourceViewRows: vi.fn(async (_project, id): Promise<SourceTreeFrame> => {
        const rows = recovered ? recoveredRows : unavailableRows;
        return {
          kind: "tree",
          view_id: id,
          intent_revision: "ir-1",
          projection_revision: recovered ? "pr-2" : "pr-1",
          sections: recovered
            ? [{ kind: "project", start: 0 }, { kind: "workers", start: 1 }]
            : [{ kind: "project", start: 0 }],
          workers_unavailable: !recovered,
          extent: { rows: rows.length, complete: true },
          span: { start: 0, end: rows.length },
          anchor: { root_id: "r1", path: "." },
          rows,
          ancestors: [],
        };
      }),
      applySourceViewIntent: vi.fn(async () => currentView()),
      locateSourceView: vi.fn(async () => ({
        kind: "tree" as const,
        view_id: "view-unavail",
        projection_revision: recovered ? "pr-2" : "pr-1",
        pending: false,
        visible: true,
        index: 0,
        address: { root_id: "r1", path: "." },
      })),
      replaceSourceViewportInterest: vi.fn(async () => undefined),
      releaseSourceViewportInterest: vi.fn(async () => undefined),
    });

    render(() => (
      <FilesTree
        projectId="p1"
        workspaceId="w1"
        roots={ROOTS}
        client={client}
        chatId="chat-1"
        activeFile={null}
        selectedEntry={null}
        onSelectEntry={vi.fn()}
        onOpenFile={vi.fn()}
        createEntry={vi.fn(async () => "x")}
      />
    ));

    const unavailableRow = await screen.findByTestId("files-tree-workers-unavailable-row");
    const unavailableEl = screen.getByTestId("files-tree-workers-unavailable");
    expect(unavailableEl.textContent).toBe("Workers couldn't be loaded");
    const actionRow = screen.getByTestId("files-tree-workers-unavailable-action-row");
    const retryBtn = screen.getByTestId("files-tree-workers-retry");
    expect(retryBtn.textContent).toBe("Try again");
    expect(unavailableRow.contains(retryBtn)).toBe(false);
    expect(actionRow.contains(retryBtn)).toBe(true);

    // Clicking "Try again" refreshes the paged view and clears both unavailable rows on recovery.
    const getCallsBefore = getSourceView.mock.calls.length;
    recovered = true;
    fireEvent.click(retryBtn);

    await waitFor(() => {
      expect(getSourceView.mock.calls.length).toBeGreaterThan(getCallsBefore);
      expect(screen.queryByTestId("files-tree-workers-unavailable")).toBeNull();
      expect(screen.queryByTestId("files-tree-workers-unavailable-action-row")).toBeNull();
      expect(screen.queryByTestId("files-tree-workers-retry")).toBeNull();
      expect(screen.getByTestId("files-tree-workspace-label").textContent).toContain("Audit imports");
    });
  });

  it("at narrow width drops visible state words on cleared and volume-unavailable rows while keeping action buttons and full accessible names", async () => {
    const clearedWs = workerDescriptor({
      workspace_key: "ws-narrow-cleared",
      binding_job_id: "job-narrow-cleared",
      label: "Migrate schema",
      worker_name: "Migrate schema",
      state: "cleared",
    });
    const volWs = workerDescriptor({
      workspace_key: "ws-narrow-vol",
      binding_job_id: "job-narrow-vol",
      label: "External drive",
      worker_name: "External drive",
      state: "volume_unavailable",
    });
    const rows: SourceTreeRow[] = [
      { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
      {
        address: { workspace_key: "ws-narrow-cleared", root_id: "ws-narrow-cleared", path: "." },
        name: "Migrate schema",
        kind: "workspace",
        depth: 0,
        expanded: false,
        workspace_key: "ws-narrow-cleared",
        workspace_state: "cleared",
      },
      {
        address: { workspace_key: "ws-narrow-vol", root_id: "ws-narrow-vol", path: "." },
        name: "External drive",
        kind: "workspace",
        depth: 0,
        expanded: false,
        workspace_key: "ws-narrow-vol",
        workspace_state: "volume_unavailable",
      },
    ];
    const fixture = createWorkerTreeFixture({
      roots: ROOTS,
      rows,
      sections: [
        { kind: "project", start: 0 },
        { kind: "workers", start: 1 },
      ],
      worker_workspaces: [clearedWs, volWs],
    });

    render(() => (
      <div class="den-files-tree-scroll-frame" style={{ width: "168px" }}>
        <div
          class="den-files-tree-scroll"
          style={{ width: "168px", height: "300px", overflow: "auto" }}
          ref={(element) => {
            Object.defineProperties(element, {
              clientHeight: { configurable: true, value: 300 },
              clientWidth: { configurable: true, value: 168 },
              scrollHeight: { configurable: true, value: 300 },
            });
          }}
        >
          <FilesTree
            projectId="p1"
            workspaceId="w1"
            roots={ROOTS}
            client={fixture.client}
            chatId="chat-1"
            activeFile={null}
            selectedEntry={null}
            onSelectEntry={vi.fn()}
            onOpenFile={vi.fn()}
            createEntry={vi.fn(async () => "x")}
          />
        </div>
        <div data-files-tree-sticky-host />
      </div>
    ));

    await screen.findByTestId("files-tree-workers-section");

    // Neither cleared nor volume-unavailable renders a visible state word beside its action button.
    expect(screen.queryByTestId("files-tree-workspace-state")).toBeNull();

    const restoreBtn = screen.getByTestId("files-tree-workspace-restore");
    expect(restoreBtn.textContent).toBe("Restore");
    expect(restoreBtn.getAttribute("data-tip")).toBe("Cleared to save space");

    const retryBtn = screen.getByTestId("files-tree-workspace-retry");
    expect(retryBtn.textContent).toBe("Try again");
    expect(retryBtn.getAttribute("data-tip")).toBe("Drive not connected");

    const labels = screen.getAllByTestId("files-tree-workspace-label");
    const clearedLabel = labels.find((el) => el.dataset.workspaceKey === "ws-narrow-cleared");
    const volLabel = labels.find((el) => el.dataset.workspaceKey === "ws-narrow-vol");
    expect(clearedLabel?.getAttribute("aria-label")).toBe("Migrate schema, Cleared to save space");
    expect(volLabel?.getAttribute("aria-label")).toBe("External drive, Drive not connected");
  });
});
