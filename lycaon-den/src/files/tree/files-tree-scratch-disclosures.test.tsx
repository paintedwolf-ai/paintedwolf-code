import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import type {
  ProjectRoot,
  SourceChatLocation,
  SourceTreeAddress,
  SourceTreeDisclosure,
  SourceTreeFrame,
  SourceTreeIntent,
  SourceTreeRow,
  SourceTreeSection,
  SourceTreeView,
  WorkerWorkspaceDescriptor,
} from "../../api/types.ts";
import type { SourceViewsClient } from "../../api/source-views-client.ts";
import { FilesTree } from "./FilesTree.tsx";
import { restoredFilesTreeDisclosures } from "./files-tree-intent-state.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { clearWorkerWorkspacesForTests } from "../source/worker-workspaces.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";

const ROOTS: ProjectRoot[] = [
  { id: "r1", label: "app", path: "/repo/app", is_primary: true, kind: "attached", added_at: "2026-01-01T00:00:00Z" },
];

function addressKey(address: SourceTreeAddress): string {
  return `${address.workspace_key ?? ""}\0${address.root_id}\0${address.path}`;
}

function isOpen(disclosures: readonly SourceTreeDisclosure[], address: SourceTreeAddress): boolean {
  const key = addressKey(address);
  let open = false;
  for (const rule of disclosures) {
    if (addressKey(rule.address) === key) open = rule.open;
  }
  return open;
}

function createStatefulScratchHost(args: {
  viewId?: string;
  outsideLocations: SourceChatLocation[];
  workers?: WorkerWorkspaceDescriptor[];
  buildTree: (disclosures: readonly SourceTreeDisclosure[]) => {
    rows: SourceTreeRow[];
    sections: SourceTreeSection[];
  };
}) {
  const createdIntents: SourceTreeIntent[] = [];
  const discloseCommands: SourceTreeDisclosure[][] = [];
  let rev = 1;
  let intent: SourceTreeIntent = { include_workers: true, disclosures: [] };
  const viewId = args.viewId ?? "view-1";
  const workers = args.workers ?? [];

  const buildView = (): SourceTreeView => {
    const { rows } = args.buildTree(intent.disclosures ?? []);
    return {
      kind: "tree",
      id: viewId,
      workspace_id: "w1",
      roots: ROOTS,
      outside_locations: args.outsideLocations,
      worker_workspaces: workers,
      intent,
      state: "ready",
      intent_revision: `ir-${rev}`,
      projection_revision: `pr-${rev}`,
      expires_at: new Date(Date.now() + 60_000).toISOString(),
      extent: { rows: rows.length, complete: true },
      loading_directories: 0,
    };
  };

  const client: SourceViewsClient = {
    createSourceView: vi.fn(async (_project, req) => {
      if (req.kind !== "tree") throw new Error("expected tree");
      createdIntents.push(structuredClone(req.intent));
      intent = { ...req.intent, disclosures: [...(req.intent.disclosures ?? [])] };
      return buildView();
    }),
    getSourceView: vi.fn(async () => buildView()),
    releaseSourceView: vi.fn(async () => undefined),
    createSourcePresentation: vi.fn(async () => {
      const view = buildView();
      return { id: `pres-${view.projection_revision}`, view };
    }),
    releaseSourcePresentation: vi.fn(async () => undefined),
    getSourceViewRows: vi.fn(async (_project, id, query) => {
      const view = buildView();
      const { rows, sections } = args.buildTree(intent.disclosures ?? []);
      const start = query.offset ?? 0;
      const end = Math.min(rows.length, start + (query.limit ?? 200));
      const target = query.anchor
        ? Math.max(0, rows.findIndex(row => addressKey(row.address) === addressKey(query.anchor!)))
        : undefined;
      const frame: SourceTreeFrame = {
        kind: "tree",
        view_id: id,
        intent_revision: view.intent_revision,
        projection_revision: view.projection_revision,
        sections,
        extent: view.extent,
        span: { start, end },
        anchor: rows[start]?.address ?? { root_id: "r1", path: "." },
        ...(target !== undefined ? { target } : {}),
        rows: rows.slice(start, end),
        ancestors: [],
      };
      return frame;
    }),
    applySourceViewIntent: vi.fn(async (_project, _id, req) => {
      if (req.kind !== "tree") throw new Error("expected tree");
      const current = [...(intent.disclosures ?? [])];
      if (req.command.kind === "toggle") {
        const key = addressKey(req.command.address);
        const nextOpen = !isOpen(current, req.command.address);
        const filtered = current.filter(rule => addressKey(rule.address) !== key);
        if (nextOpen) filtered.push({ address: req.command.address, open: true, recursive: false });
        intent = { ...intent, disclosures: filtered };
      } else if (req.command.kind === "disclose") {
        discloseCommands.push(structuredClone(req.command.disclosures));
        let next = current;
        for (const rule of req.command.disclosures) {
          const key = addressKey(rule.address);
          next = next.filter(item => addressKey(item.address) !== key);
          if (rule.open) next.push(rule);
        }
        intent = { ...intent, disclosures: next };
      } else if (req.command.kind === "select_chat") {
        intent = { ...intent, chat_id: req.command.chat_id };
      }
      rev += 1;
      return buildView();
    }),
    locateSourceView: vi.fn(async () => ({
      kind: "tree" as const,
      view_id: viewId,
      projection_revision: `pr-${rev}`,
      pending: false,
      visible: true,
      index: 0,
      address: { root_id: "r1", path: "." },
    })),
    replaceSourceViewportInterest: vi.fn(async () => undefined),
    releaseSourceViewportInterest: vi.fn(async () => undefined),
  } as unknown as SourceViewsClient;

  return { client, createdIntents, discloseCommands };
}

function renderTree(client: SourceViewsClient, chatId: string) {
  return render(() => (
    <FilesTree
      projectId="p1"
      workspaceId="w1"
      roots={ROOTS}
      client={client}
      chatId={chatId}
      activeFile={null}
      selectedEntry={null}
      onSelectEntry={vi.fn()}
      onOpenFile={vi.fn()}
      createEntry={vi.fn(async () => "x")}
    />
  ));
}

describe("FilesTree scratch folder disclosure persistence", () => {
  beforeEach(() => {
    localStorage.clear();
    resetAppStateSnapshotForTests();
    clearWorkerWorkspacesForTests();
  });

  afterEach(() => {
    localStorage.clear();
    resetAppStateSnapshotForTests();
    clearWorkerWorkspacesForTests();
    vi.restoreAllMocks();
  });

  it("remembers an opened chat scratch folder when the view is recreated", async () => {
    const chatScratch: SourceChatLocation = {
      id: "loc-chat-scratch",
      session_id: "chat-1",
      root_id: "outside",
      anchor: "data/scratch/chat-1",
      path: "/data/scratch/chat-1",
      kind: "folder",
      label: "@scratch",
      hidden: false,
      available: true,
    };
    const buildTree = (disclosures: readonly SourceTreeDisclosure[]) => {
      const scratchOpen = isOpen(disclosures, { root_id: chatScratch.id, path: "." });
      const rows: SourceTreeRow[] = [
        { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
        { address: { root_id: chatScratch.id, path: "." }, name: "@scratch", kind: "directory", depth: 0, expanded: scratchOpen },
        ...(scratchOpen ? [
          { address: { root_id: chatScratch.id, path: "notes.md" }, name: "notes.md", kind: "file" as const, depth: 1, expanded: false },
        ] : []),
      ];
      return {
        rows,
        sections: [
          { kind: "project" as const, start: 0 },
          { kind: "outside" as const, start: 1 },
        ],
      };
    };

    const first = createStatefulScratchHost({ viewId: "view-1", outsideLocations: [chatScratch], buildTree });
    const mounted = renderTree(first.client, "chat-1");

    const scratchButton = await screen.findByText("@scratch");
    expect(screen.queryByText("notes.md")).toBeNull();
    fireEvent.click(scratchButton);
    await waitFor(() => expect(screen.getByText("notes.md")).toBeTruthy());

    // Scratch disclosures stay out of the project store.
    expect(restoredFilesTreeDisclosures("w1") ?? []).toEqual([]);

    mounted.unmount();

    const second = createStatefulScratchHost({ viewId: "view-2", outsideLocations: [chatScratch], buildTree });
    renderTree(second.client, "chat-1");

    await waitFor(() => expect(screen.getByText("notes.md")).toBeTruthy());
  });

  it("remembers an opened worker scratch folder when the view is recreated", async () => {
    const worker: WorkerWorkspaceDescriptor = {
      workspace_key: "ws-worker",
      worker_record_id: "rec-worker",
      preparation: 1,
      binding_job_id: "job-worker",
      label: "Audit imports",
      worker_name: "Audit imports",
      state: "none",
      roots: [],
    };
    const workerScratch: SourceChatLocation = {
      id: "loc-worker-scratch",
      session_id: "chat-1",
      root_id: "outside",
      anchor: "data/scratch/worker-1",
      path: "/data/scratch/worker-1",
      kind: "folder",
      label: "@scratch (Audit imports)",
      hidden: false,
      available: true,
      workspace_key: worker.workspace_key,
    };
    const workerAddress: SourceTreeAddress = { workspace_key: worker.workspace_key, root_id: worker.workspace_key, path: "." };
    const scratchAddress: SourceTreeAddress = { root_id: workerScratch.id, path: "." };

    const buildTree = (disclosures: readonly SourceTreeDisclosure[]) => {
      const workerOpen = isOpen(disclosures, workerAddress);
      const scratchOpen = isOpen(disclosures, scratchAddress);
      const rows: SourceTreeRow[] = [
        { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
        {
          address: workerAddress,
          name: worker.label,
          kind: "workspace",
          depth: 0,
          expanded: workerOpen,
          workspace_key: worker.workspace_key,
          workspace_state: worker.state,
        },
        ...(workerOpen ? [
          { address: scratchAddress, name: "@scratch", kind: "directory" as const, depth: 1, expanded: scratchOpen },
          ...(scratchOpen ? [
            { address: { root_id: workerScratch.id, path: "report.md" }, name: "report.md", kind: "file" as const, depth: 2, expanded: false },
          ] : []),
        ] : []),
      ];
      return {
        rows,
        sections: [
          { kind: "project" as const, start: 0 },
          { kind: "workers" as const, start: 1 },
        ],
      };
    };

    const first = createStatefulScratchHost({
      viewId: "view-1",
      outsideLocations: [workerScratch],
      workers: [worker],
      buildTree,
    });
    const mounted = renderTree(first.client, "chat-1");

    fireEvent.click(await screen.findByTestId("files-tree-workspace-label"));
    const scratchButton = await screen.findByText("@scratch");
    expect(screen.queryByText("report.md")).toBeNull();
    fireEvent.click(scratchButton);
    await waitFor(() => expect(screen.getByText("report.md")).toBeTruthy());

    expect(restoredFilesTreeDisclosures("w1") ?? []).toEqual([]);

    mounted.unmount();

    const second = createStatefulScratchHost({
      viewId: "view-2",
      outsideLocations: [workerScratch],
      workers: [worker],
      buildTree,
    });
    renderTree(second.client, "chat-1");

    await waitFor(() => expect(screen.getByText("report.md")).toBeTruthy());
  });

  it("does not open a scratch folder in another chat", async () => {
    const chatScratch: SourceChatLocation = {
      id: "loc-shared-id",
      session_id: "chat-1",
      root_id: "outside",
      anchor: "data/scratch/chat-1",
      path: "/data/scratch/chat-1",
      kind: "folder",
      label: "@scratch",
      hidden: false,
      available: true,
    };
    const buildTree = (disclosures: readonly SourceTreeDisclosure[]) => {
      const scratchOpen = isOpen(disclosures, { root_id: chatScratch.id, path: "." });
      const rows: SourceTreeRow[] = [
        { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
        { address: { root_id: chatScratch.id, path: "." }, name: "@scratch", kind: "directory", depth: 0, expanded: scratchOpen },
        ...(scratchOpen ? [
          { address: { root_id: chatScratch.id, path: "notes.md" }, name: "notes.md", kind: "file" as const, depth: 1, expanded: false },
        ] : []),
      ];
      return {
        rows,
        sections: [
          { kind: "project" as const, start: 0 },
          { kind: "outside" as const, start: 1 },
        ],
      };
    };

    const first = createStatefulScratchHost({ viewId: "view-1", outsideLocations: [chatScratch], buildTree });
    const mounted = renderTree(first.client, "chat-1");

    fireEvent.click(await screen.findByText("@scratch"));
    await waitFor(() => expect(screen.getByText("notes.md")).toBeTruthy());
    mounted.unmount();

    const otherScratch: SourceChatLocation = { ...chatScratch, session_id: "chat-2" };
    const other = createStatefulScratchHost({ viewId: "view-2", outsideLocations: [otherScratch], buildTree });
    renderTree(other.client, "chat-2");

    await screen.findByText("@scratch");
    await Promise.resolve();
    await Promise.resolve();
    expect(other.createdIntents[0]?.disclosures ?? []).toEqual([]);
    expect(other.discloseCommands).toEqual([]);
    expect(screen.queryByText("notes.md")).toBeNull();
  });

  it.each(["missing", "unavailable"] as const)(
    "drops a %s scratch folder quietly when the view is recreated",
    async (goneKind) => {
      const notices = createNoticeStore();
      registerNoticePublisher(notices);
      try {
        const chatScratch: SourceChatLocation = {
          id: "loc-chat-scratch",
          session_id: "chat-1",
          root_id: "outside",
          anchor: "data/scratch/chat-1",
          path: "/data/scratch/chat-1",
          kind: "folder",
          label: "@scratch",
          hidden: false,
          available: true,
        };
        const buildOpenTree = (disclosures: readonly SourceTreeDisclosure[]) => {
          const scratchOpen = isOpen(disclosures, { root_id: chatScratch.id, path: "." });
          const rows: SourceTreeRow[] = [
            { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
            { address: { root_id: chatScratch.id, path: "." }, name: "@scratch", kind: "directory", depth: 0, expanded: scratchOpen },
            ...(scratchOpen ? [
              { address: { root_id: chatScratch.id, path: "notes.md" }, name: "notes.md", kind: "file" as const, depth: 1, expanded: false },
            ] : []),
          ];
          return {
            rows,
            sections: [
              { kind: "project" as const, start: 0 },
              { kind: "outside" as const, start: 1 },
            ],
          };
        };

        const first = createStatefulScratchHost({ viewId: "view-1", outsideLocations: [chatScratch], buildTree: buildOpenTree });
        const mounted = renderTree(first.client, "chat-1");

        fireEvent.click(await screen.findByText("@scratch"));
        await waitFor(() => expect(screen.getByText("notes.md")).toBeTruthy());
        mounted.unmount();

        const nextLocations = goneKind === "missing" ? [] : [{ ...chatScratch, available: false }];
        const buildGoneTree = () => ({
          rows: [
            { address: { root_id: "r1", path: "." }, name: "app", kind: "directory" as const, depth: 0, expanded: true },
            { address: { root_id: "r1", path: "README.md" }, name: "README.md", kind: "file" as const, depth: 1, expanded: false },
          ],
          sections: [{ kind: "project" as const, start: 0 }],
        });
        const second = createStatefulScratchHost({ viewId: "view-2", outsideLocations: nextLocations, buildTree: buildGoneTree });
        renderTree(second.client, "chat-1");

        await screen.findByText("README.md");
        await Promise.resolve();
        await Promise.resolve();
        expect(second.discloseCommands).toEqual([]);
        expect([...notices.index().values()].flat()).toEqual([]);
      } finally {
        registerNoticePublisher(null);
      }
    },
  );
});
