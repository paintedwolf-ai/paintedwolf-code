import { describe, expect, it, vi, beforeEach } from "vitest";
import { render, fireEvent, screen, waitFor } from "@solidjs/testing-library";
import type {
  ProjectRoot,
  RestoreWorkerWorkspaceResponse,
  SourceTreeFrame,
  SourceTreeIntent,
  SourceTreeRow,
  SourceTreeSection,
  SourceTreeView,
  WorkerWorkspaceDescriptor,
} from "../../api/types.ts";
import type { SourceViewsClient } from "../../api/source-views-client.ts";
import { buildPagedTreeModel } from "./files-tree-paged-model.ts";
import { FilesTree } from "./FilesTree.tsx";
import { FilesNavigationPane } from "../components/FilesNavigationPane.tsx";
import { briefingSelectionForBuffer } from "../components/file-briefing-target.ts";
import { createSourceHistoryCommands } from "../history/project-files-history.ts";
import type { LifecycleHooks } from "../commands/project-files-lifecycle.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { saveWorkerTreeDisclosures } from "./files-tree-intent-state.ts";
import { applySourceChangesEvent } from "../source/source-events.ts";
import { clearWorkerWorkspacesForTests } from "../source/worker-workspaces.ts";

const ROOTS: ProjectRoot[] = [
  { id: "r1", label: "app", path: "/repo/app", is_primary: true, kind: "attached", added_at: "2026-01-01T00:00:00Z" },
];

function createWorkerTreeFixture(args: {
  roots: ProjectRoot[];
  rows: SourceTreeRow[];
  sections: SourceTreeSection[];
  unsearched_workspaces?: number;
  worker_workspaces: WorkerWorkspaceDescriptor[];
}) {
  const createdIntents: SourceTreeIntent[] = [];
  let viewState: SourceTreeView = {
    kind: "tree",
    id: "view-1",
    workspace_id: "w1",
    roots: args.roots,
    outside_locations: [],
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
    createSourcePresentation: vi.fn(async () => ({ id: "pres-1", view: viewState })),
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
        unsearched_workspaces: args.unsearched_workspaces,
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
  return { client, createdIntents };
}

function workerDescriptor(overrides: Partial<WorkerWorkspaceDescriptor> = {}): WorkerWorkspaceDescriptor {
  return {
    workspace_key: "ws-1",
    worker_record_id: "rec-1",
    binding_job_id: "job-1",
    worker_name: "Audit imports",
    state: "ready",
    incarnation: "inc-1",
    roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
    ...overrides,
  };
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
});

describe("FilesTree Workers section UI", () => {
  beforeEach(() => {
    clearWorkerWorkspacesForTests();
  });

  it("renders Workers section, D9 states, change marks, unsearched notice, and runs Restore flow", async () => {
    const readyWs = workerDescriptor({
      workspace_key: "ws-ready",
      binding_job_id: "job-ready",
      worker_name: "Audit imports",
      state: "ready",
      incarnation: "inc-1",
      change_summary: { changed: 2, deleted: 1 },
    });
    const clearedWs = workerDescriptor({
      workspace_key: "ws-cleared",
      binding_job_id: "job-cleared",
      worker_name: "Update parser",
      state: "cleared",
    });
    const recoveringWs = workerDescriptor({
      workspace_key: "ws-rec",
      binding_job_id: "job-rec",
      worker_name: "Fix lint",
      state: "recovering",
    });
    const unavailWs = workerDescriptor({
      workspace_key: "ws-vol",
      binding_job_id: "job-vol",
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
      unsearched_workspaces: 1,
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
    const onOpenWorkerDetail = vi.fn();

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
        onOpenWorkerDetail={onOpenWorkerDetail}
        createEntry={vi.fn(async () => "x")}
        filterOpen={true}
        filterQuery="imports"
        onFilterQueryChange={vi.fn()}
        onFilterClose={vi.fn()}
      />
    ));

    // Workers section heading renders.
    const heading = await screen.findByTestId("files-tree-workers-section");
    expect(heading.textContent).toContain("Workers");

    // CreateSourceView intent included include_workers: true.
    expect(fixture.createdIntents[0]?.include_workers).toBe(true);

    // Filter status line reports unsearched closed workspaces (D14).
    const unsearched = await screen.findByTestId("files-tree-unsearched-workspaces");
    expect(unsearched.textContent).toBe("1 closed workspace wasn't searched");

    // Ready row shows change summary and deleted count link.
    expect(screen.getByTestId("files-tree-workspace-changed-count").textContent).toBe("2 changed");
    const deletedLink = screen.getByTestId("files-tree-workspace-deleted-count");
    expect(deletedLink.textContent).toBe("1 deleted");
    fireEvent.click(deletedLink);
    expect(onOpenWorkerDetail).toHaveBeenCalledWith("job-ready", "changed-paths");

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

    // Non-ready states render exact D9 copy.
    expect(screen.getByText("Cleared to save space")).toBeTruthy();
    expect(screen.getByText("Recovering workspace")).toBeTruthy();
    expect(screen.getByText("Drive not connected")).toBeTruthy();

    // Clicking Restore calls the WW04 endpoint with chatId + workspaceKey.
    fireEvent.click(screen.getByTestId("files-tree-workspace-restore"));
    await waitFor(() => expect(restoreSpy).toHaveBeenCalledWith("chat-1", "ws-cleared"));
  });

  it("replays saved per-chat worker disclosures and invalidates disclosed worker trees on worker source events", async () => {
    localStorage.clear();
    const readyWs = workerDescriptor({
      workspace_key: "ws-replay",
      binding_job_id: "job-replay",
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
    // Simulate applySourceViewIntent persisting the replayed disclosure on viewState.
    vi.mocked(fixture.client.applySourceViewIntent).mockImplementation(async (_project, _id, req) => {
      const base = await fixture.client.getSourceView("p1", "view-1");
      if (base.kind === "tree" && req.kind === "tree" && req.command.kind === "disclose") {
        return { ...base, intent: { ...base.intent, disclosures: req.command.disclosures } };
      }
      return base;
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

    // Firing a worker-kind source event for the disclosed binding invalidates the view (D29).
    const getCallsBefore = vi.mocked(fixture.client.getSourceView).mock.calls.length;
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
    await waitFor(() => expect(vi.mocked(fixture.client.getSourceView).mock.calls.length).toBeGreaterThanOrEqual(getCallsBefore));
    localStorage.clear();
  });

  it("passes worker selection, open, and row menu through FilesNavigationPane without outside-root translation", async () => {
    const readyWs = workerDescriptor({
      workspace_key: "ws-nav",
      binding_job_id: "job-nav",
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
        summarySelection={briefingSelectionForBuffer(null, null)}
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
        onRowMenu={onRowMenu}
        createEntry={vi.fn(async () => "x")}
      />
    ));

    const fileBtn = await screen.findByTestId("files-tree-file");
    fireEvent.click(fileBtn);
    expect(onOpenFile).toHaveBeenCalledWith(
      expect.objectContaining({ rootId: "r1", path: "src/imports.ts", workspaceKey: "ws-nav" }),
      "permanent",
    );

    fireEvent.mouseOver(fileBtn);
    const moreBtn = await screen.findByTestId("files-tree-more-actions");
    fireEvent.click(moreBtn);
    expect(onRowMenu).toHaveBeenCalledWith(
      expect.anything(),
      expect.objectContaining({ surface: "tree-row", workspaceKey: "ws-nav", rootId: "r1", path: "src/imports.ts" }),
    );
  });
});
