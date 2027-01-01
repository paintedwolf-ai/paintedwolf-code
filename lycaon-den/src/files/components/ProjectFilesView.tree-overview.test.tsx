import { flush } from "solid-js";
import "../../test/document-outbox-fixture.ts";
import { stubFilesClient } from "../../test/source-client-fixture.ts";
import { PROJECT, ROOTS, BLUEPRINT_PATH, resetProjectFilesViewTest, sourceWorkspace } from "./project-files-view-test-harness.ts";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import type { ProjectRoot, SourceTreeRow, SourceView, WorkerWorkspaceDescriptor } from "../../api/types.ts";
import { ProjectFilesView } from "./ProjectFilesView.tsx";
import { createAppStore } from "../../store/app-state.ts";
import { resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
import { projectFilesState } from "../documents/files-buffer-state.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { fileBufferKey } from "./project-files-model.ts";

describe("ProjectFilesView stage chrome", () => {
  beforeEach(resetProjectFilesViewTest);
  afterEach(() => vi.useRealTimers());

  it("hides the tree without leaving a second navigation rail", () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={ROOTS}
        client={null}
      />
    ));

    const toggle = screen.getByTestId("files-tree-toggle");
    expect(toggle.getAttribute("aria-pressed")).toBe("true");
    fireEvent.click(toggle);
    flush();

    expect(toggle.getAttribute("aria-pressed")).toBe("false");
    expect(screen.getByTestId("files-tree-pane").hidden).toBe(true);
    expect(screen.getByTestId("files-tree-resize").hidden).toBe(true);
    expect(
      screen
        .getByTestId("files-tree-scroll")
        .hasAttribute("data-overlayscrollbars"),
    ).toBe(false);
    expect(screen.getAllByTestId("files-tree-toggle")).toHaveLength(1);
    expect(screen.getByTestId("files-tab-strip")).toBeTruthy();
  });

  it("claims the navigator when showing a person-hidden tree", () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={ROOTS}
        client={null}
      />
    ));

    const toggle = screen.getByTestId("files-tree-toggle");
    fireEvent.click(toggle);
    flush();
    expect(toggle.getAttribute("aria-pressed")).toBe("false");

    fireEvent.click(toggle);
    flush();
    const view = screen.getByTestId("project-files-view");
    expect(toggle.getAttribute("aria-pressed")).toBe("true");
    expect(view.classList.contains("project-files-view--tree-claimed")).toBe(
      true,
    );
    expect(screen.getByTestId("files-tree-pane").hidden).toBe(false);
  });

  it("hosts one document with the Files buffer and no stage navigation", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const onSessionChange = vi.fn();
    render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={ROOTS}
        client={null}
        document={{
          rootId: "r1",
          path: BLUEPRINT_PATH,
          initialMarkdownView: "preview",
          onSessionChange,
        }}
      />
    ));

    const host = screen.getByTestId("project-files-view");
    expect(host.classList.contains("project-files-view--document")).toBe(true);
    expect(projectFilesState(PROJECT).activeKey).toBe(
      fileBufferKey("r1", BLUEPRINT_PATH),
    );
    expect(onSessionChange).toHaveBeenCalledWith(
      expect.objectContaining({ save: expect.any(Function) }),
    );
    await waitFor(() => {
      expect(screen.getByTestId("files-editor-md-preview")).toBeTruthy();
    });
  });

  it("selects the first project root and summarizes it when no tabs are open", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={ROOTS}
        client={null}
      />
    ));

    expect(await screen.findByTestId("files-root-summary")).toBeTruthy();
    expect(screen.getByTestId("files-root-summary-path").textContent).toBe(
      "/repo",
    );
    expect(screen.getByTestId("files-root-summary-role").textContent).toBe(
      "Primary root",
    );
    expect(screen.getByTestId("files-tab-strip")).toBeTruthy();
    expect(screen.getByTestId("files-tabs").childElementCount).toBe(0);
    const emptyToolbar = screen.getByTestId("files-editor-toolbar-empty");
    expect(
      [...emptyToolbar.querySelectorAll("button")].every(
        (button) => button.disabled,
      ),
    ).toBe(true);
    expect(
      screen.getByTestId("files-root-summary").getAttribute("data-first-time-tip-anchor"),
    ).toBe("files-project-roots");
    await waitFor(() => expect(
      document
        .querySelector('[data-testid="files-tree-dir"][data-root="r1"]')
        ?.classList.contains("den-files-tree__row--active"),
    ).toBe(true));
  });

  it("routes navigation to each resolved checkout and omits the chat on shared trees", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const selectChat = (id: string) => appStore.actions.setCurrentSession({
      mode: "agent",
      started: true,
      root_session_id: id,
      id,
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: PROJECT,
      workspace_path: ROOTS[0]!.path,
      title: "Checkout",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    const client = stubFilesClient({
      ...getLycaonClient()!,
      getSourceWorkspace: async (_project: string, session?: string) => {
        if (!session || session === "shared") return sourceWorkspace("project", ROOTS);
        const roots = ROOTS.map(root => ({ ...root, path: root.path + "/" + session }));
        return sourceWorkspace(session + "-checkout", roots, true);
      },
      browseProjectSource: async (_project: string, input: { rootId: string; dir: string }, session?: string) => ({
        workspace_id: session ? session + "-checkout" : "project",
        root_id: input.rootId,
        dir: input.dir,
        watch_complete: true,
        entries: [],
      }),
    });
    const open = vi.fn(client.createSourceView);
    client.createSourceView = open;

    selectChat("first");
    render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={ROOTS}
        client={client}
      />
    ));

    for (const address of ["first", "second", undefined]) {
      if (address !== "first") selectChat(address ?? "shared");
      const workspace = address ? address + "-checkout" : "project";
      const path = address ? ROOTS[0]!.path + "/" + address : ROOTS[0]!.path;
      await waitFor(() => {
        expect(screen.getByTestId("files-root-summary-path").textContent).toBe(path);
        const trees = open.mock.calls.flatMap(([project, request]) =>
          request.kind === "tree" && request.workspace_id === workspace
            ? [{ project, session: request.session_id }]
            : [],
        );
        expect(trees.length).toBeGreaterThan(0);
        for (const tree of trees) expect(tree).toEqual({ project: PROJECT, session: address });
      });
    }
  });

  it("opens a worker in the selected chat from the counts on its folder", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    appStore.actions.setCurrentSession({
      mode: "agent", started: true, id: "chat-1", root_session_id: "chat-1", project_id: PROJECT,
      owner_person_id: "00000000-0000-4000-8000-000000000002", workspace_path: ROOTS[0]!.path, title: "Chat",
      posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t",
    });
    const worker: WorkerWorkspaceDescriptor = {
      workspace_key: "ws-1", worker_record_id: "rec-1", preparation: 1, binding_job_id: "job-1", label: "Cleanup", worker_name: "Cleanup",
      state: "ready", incarnation: "inc-1", roots: [], change_summary: { changed: 0, deleted: 2 },
    };
    const row: SourceTreeRow = {
      address: { workspace_key: "ws-1", root_id: "ws-1", path: "." }, name: "Cleanup", kind: "workspace", depth: 0, expanded: false,
      workspace_key: "ws-1", workspace_state: "ready", incarnation: "inc-1", change_summary: worker.change_summary,
    };
    const client = stubFilesClient({
      ...getLycaonClient()!,
      getSourceWorkspace: async () => sourceWorkspace("project", ROOTS),
      browseProjectSource: async (_project: string, input: { rootId: string; dir: string }) =>
        ({ workspace_id: "project", root_id: input.rootId, dir: input.dir, watch_complete: true, entries: [] }),
    });
    const withWorker = (view: SourceView): SourceView => view.kind === "tree"
      ? { ...view, worker_workspaces: [worker], extent: { ...view.extent, rows: view.extent.rows + 1 } }
      : view;
    const { createSourceView, getSourceView, createSourcePresentation, getSourceViewRows } = client;
    client.createSourceView = async (...args) => withWorker(await createSourceView(...args));
    client.getSourceView = async (...args) => withWorker(await getSourceView(...args));
    client.createSourcePresentation = async (...args) => {
      const shown = await createSourcePresentation(...args);
      return { ...shown, view: withWorker(shown.view) };
    };
    client.getSourceViewRows = async (...args) => {
      const frame = await getSourceViewRows(...args);
      if (frame.kind !== "tree") return frame;
      const start = frame.extent.rows;
      return {
        ...frame, rows: [...frame.rows, row], span: { start: frame.span.start, end: start + 1 }, extent: { ...frame.extent, rows: start + 1 },
        sections: [...frame.sections, { kind: "workers", start }],
      };
    };
    const reveal = vi.fn();
    render(() => (
      <ProjectFilesView projectId={PROJECT} appStore={appStore} roots={ROOTS} client={client} onRevealInTranscript={reveal} />
    ));

    fireEvent.click(await screen.findByTestId("files-tree-workspace-deleted-count"));
    expect(reveal).toHaveBeenCalledWith({ sessionId: "chat-1", workerId: "job-1" });
  });

  it("shows the selected root's summary when another root is clicked", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const roots: ProjectRoot[] = [
      ...ROOTS,
      {
        id: "r2",
        path: "/packages/docs",
        label: "docs",
        is_primary: false,
        added_at: "2026-02-01T00:00:00Z",
        kind: "attached",
      },
    ];
    const base = getLycaonClient()!;
    const client = stubFilesClient({
      ...base,
      getSourceWorkspace: vi.fn(async () => sourceWorkspace("workspace-1", roots)),
    });
    render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={roots}
        client={client}
      />
    ));

    await waitFor(
      () =>
        expect(
          screen
            .getByTestId("project-files-stage-boundary")
            .getAttribute("data-ready"),
        ).toBe("true"),
    );
    fireEvent.click(screen.getByRole("button", { name: "@docs" }));
    flush();

    expect(screen.getByTestId("files-root-summary-path").textContent).toBe(
      "/packages/docs",
    );
    expect(screen.getByTestId("files-root-summary-role").textContent).toBe(
      "Additional root",
    );
  });

  it("shows a compact summary when a folder is selected with no tabs open", async () => {
    resetProjectFilesForTests();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const browseProjectSource = vi.fn(
      async (_projectId: string, input: { rootId: string; dir: string }) => ({
        workspace_id: "workspace-1",
        root_id: input.rootId,
        dir: input.dir,
        watch_complete: true,
        entries:
          input.dir === "."
            ? [{ name: "docs", is_dir: true }]
            : [
                { name: "guides", is_dir: true },
                { name: "README.md", is_dir: false },
              ],
      }),
    );
    const client = stubFilesClient({
      getSourceWorkspace: vi.fn(async () => ({
        workspace_id: "workspace-1",
        roots: ROOTS.map((root) => ({ id: root.id, path: root.path })),
      })),
      listProjectSourcePins: vi.fn(async () => ({ pins: [] })),
      browseProjectSource,
    });
    render(() => (
      <ProjectFilesView
        projectId={PROJECT}
        appStore={appStore}
        roots={ROOTS}
        client={client}
      />
    ));

    await waitFor(
      () =>
        expect(
          screen
            .getByTestId("project-files-stage-boundary")
            .getAttribute("data-ready"),
        ).toBe("true"),
    );
    fireEvent.click(await screen.findByRole("button", { name: "docs" }));
    flush();

    expect(screen.getByTestId("files-folder-summary")).toBeTruthy();
    expect(screen.queryByTestId("files-root-summary")).toBeNull();
    expect(screen.getByTestId("files-folder-summary-path").textContent).toBe(
      "@repo/docs",
    );
    await waitFor(() =>
      expect(screen.getByTestId("files-folder-summary-count").textContent).toBe(
        "2 items",
      ),
    );
  });
});
