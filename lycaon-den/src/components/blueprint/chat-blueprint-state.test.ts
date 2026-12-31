import "../../test/document-outbox-fixture.ts";
import { DocumentFixture } from "../../test/document-fixture.ts";
import { connectFilesEditorDocuments } from "../../files/documents/files-document-opening.ts";
import { editorReplica, resolveEditorDocument, resetEditorDocumentsForTests } from "../../files/documents/editor-document.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createChatBlueprintState } from "./chat-blueprint-state.ts";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type {
  Blueprint,
  Project,
  WorkflowRun,
  WorkflowSummary,
} from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { overlayRel } from "../../platform/files/overlay-dir.ts";
import { emptyProjects } from "../../test/projects-fixture.ts";
import { applyFilesBufferDraft, applyFilesBufferLoad, applyFilesBufferEditorDocument } from "../../files/documents/project-files-buffer-io.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "../../files/documents/project-files-buffer-lifecycle.ts";
import { projectFilesState } from "../../files/documents/files-buffer-state.ts";
import {
  filesTreeCollapsed,
  resetFilesTreeWindowStateForTests,
} from "../../files/tree/files-tree-window-state.ts";
import { resetBlueprintWorkspaceOffersForTests } from "../../blueprint/blueprint-workspace-modal.ts";

const mocks = vi.hoisted(() => ({ client: null as LycaonClient | null }));

// Reset module-scoped offers between fixtures.
afterEach(() => {
  mocks.client = null;
  resetBlueprintWorkspaceOffersForTests();
  resetEditorDocumentsForTests();
});

vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => mocks.client,
}));

function minimalStore(overrides: Partial<AppStore["state"]> = {}): AppStore {
  return {
    state: {
      messages: [],
      workflowRuns: [],
      ...overrides,
    },
    actions: { reportError: vi.fn() },
  } as unknown as AppStore;
}

const BLUEPRINT_PATH = overlayRel("blueprints", "plan-1.md");

/** The host's path filter answers the bound blueprint's summary. */
const listBlueprintAtPath = () =>
  vi.fn(async () => [
    {
      id: "bp-1",
      path: BLUEPRINT_PATH,
      title: "Plan",
      status: "draft" as const,
      version: 1,
      updated_at: "2025-01-01T00:00:00Z",
    },
  ]);

const planUi = {
  current_phase_label: "Waiting for your approval",
  human_approval_awaiting: true,
} satisfies NonNullable<WorkflowRun["ui"]>;

const planRun = {
  id: "run-1",
  workflow_id: "plan",
  workflow_version: "1.0.0",
  revision: 1,
  status: "running",
  blueprint_path: BLUEPRINT_PATH,
  ui: planUi,
} as WorkflowRun;

// Blueprint actions follow the catalog entry.
const planCatalog: readonly WorkflowSummary[] = [
  { id: "plan", version: "1.0.0", name: "Plan", supports_blueprints: true },
];

function createBlueprintState(overrides: {
  catalogRun?: () => WorkflowRun | null;
  catalog?: () => readonly WorkflowSummary[];
  onOpenFiles?: () => void;
  appStore?: AppStore;
  projects?: readonly Project[];
  clientOrThrow?: () => LycaonClient;
  withWorkflow?: (fn: () => Promise<void>) => void;
  exitWorkflow?: (reason?: string) => void;
} = {}) {
  const fixture = createRoot((dispose) => {
    const state = createChatBlueprintState({
      appStore: overrides.appStore ?? minimalStore(),
      sessionId: () => "sess-1",
      projectDir: () => "/repo",
      catalogRun: overrides.catalogRun ?? (() => planRun),
      catalog: overrides.catalog ?? (() => planCatalog),
      workflowsOpen: () => false,
      setWorkflowsOpen: () => {},
      withWorkflow: overrides.withWorkflow ?? ((fn) => void fn()),
      projects: overrides.projects ?? emptyProjects,
      clientOrThrow:
        overrides.clientOrThrow ??
        (() => {
          throw new Error("no client");
        }),
      onOpenFiles: overrides.onOpenFiles ?? (() => {}),
      exitWorkflow: overrides.exitWorkflow ?? (() => {}),
    });
    return { state, dispose };
  });
  flush();
  return fixture;
}

describe("createChatBlueprintState", () => {
  it.each(["approved", "canceled", "complete", "replaced"] as const)("clears revision warnings when review is %s", async (transition) => {
    const [run, setRun] = createSignal<WorkflowRun>({ ...planRun, ui: { ...planUi, plan_revision_at: "r1" } });
    const { state, dispose } = createBlueprintState({
      catalogRun: run,
      appStore: minimalStore({
        currentSession: {
          id: "sess-1",
          project_id: "project-1",
        } as AppStore["state"]["currentSession"],
      }),
    });
    try {
      await Promise.resolve();
      setRun({ ...run(), ui: { ...planUi, ...run().ui, plan_revision_at: "r2" } });
      await Promise.resolve();
      expect(state.blueprintChangedWarning()).toBe(true);
      expect(state.blueprintWarningFor(BLUEPRINT_PATH)).not.toBeNull();
      if (transition === "replaced") {
        setRun({ ...run(), id: "another-run", ui: { ...planUi, ...run().ui, plan_revision_at: "other-revision" } });
      } else {
        setRun({ ...run(), status: transition === "approved" ? "running" : transition, ui: { ...planUi, ...run().ui, human_approval_awaiting: false } });
      }
      await Promise.resolve();
      expect(state.blueprintChangedWarning()).toBe(false);
      expect(state.warning()).toBeNull();
      expect(state.blueprintWarningFor(BLUEPRINT_PATH)).toBeNull();
      setRun({ ...run(), ui: { ...planUi, ...run().ui, human_approval_awaiting: true } });
      await Promise.resolve();
      expect(state.warning()).toBeNull();
    } finally { dispose(); }
  });

  it("shows what the blueprint lacks only for the active path until a run update no longer names it", async () => {
    const otherPath = overlayRel("blueprints", "other.md");
    const [run, setRun] = createSignal<WorkflowRun>({
      ...planRun,
      ui: { ...planUi, human_approval_awaiting: false, blueprint_missing: ["Goal", "Approach"] },
    });
    const { state, dispose } = createBlueprintState({
      catalogRun: run,
      appStore: minimalStore({
        currentSession: {
          id: "sess-1",
          project_id: "project-1",
        } as AppStore["state"]["currentSession"],
      }),
    });
    try {
      await Promise.resolve();
      for (const name of ["Goal", "Approach"]) expect(state.blueprintWarningFor(BLUEPRINT_PATH)).toContain(name);
      expect(state.blueprintWarningFor(otherPath)).toBeNull();
      expect(state.canApprove()).toBe(false);

      // Retargeting moves the missing warning to the new bound path and clears the old path.
      setRun({ ...run(), blueprint_path: otherPath });
      await Promise.resolve();
      expect(state.blueprintWarningFor(BLUEPRINT_PATH)).toBeNull();
      expect(state.blueprintWarningFor(otherPath)).toContain("Goal");

      setRun({ ...run(), blueprint_path: BLUEPRINT_PATH, ui: { ...planUi, human_approval_awaiting: true, blueprint_missing: [] } });
      await Promise.resolve();
      expect(state.warning()).toBeNull();
      expect(state.blueprintWarningFor(BLUEPRINT_PATH)).toBeNull();
      expect(state.canApprove()).toBe(true);
    } finally { dispose(); }
  });

    it("rejects by ending the run and closing the workspace", () => {
    const reasons: (string | undefined)[] = [];
    const { state, dispose } = createBlueprintState({
      exitWorkflow: (reason) => reasons.push(reason),
    });
    flush(() => state.openReview());
    flush(() => state.reject());
    expect(state.reviewOpen()).toBe(false);
    expect(reasons).toHaveLength(1);
    expect(reasons[0]).toContain("rejected");
    dispose();
  });

  it("derives awaitingApproval from host WorkflowRun.ui flag", () => {
    const { state, dispose } = createBlueprintState();
    expect(state.awaitingApproval()).toBe(true);
    dispose();
  });

  it("gates approval on host human_approval_awaiting only", () => {
    const { state, dispose } = createBlueprintState();
    expect(state.canApprove()).toBe(true);
    dispose();
  });

  it("cannot approve when host is not awaiting approval", () => {
    // Transcript text that reads like an approval decides nothing.
    const { state, dispose } = createBlueprintState({
      catalogRun: () =>
        ({
          ...planRun,
          ui: { human_approval_awaiting: false },
        }) as WorkflowRun,
      appStore: minimalStore({
        messages: [{ id: "m1", role: "assistant", content: "Plan approved. plan_approved" }] as never,
      }),
    });
    expect(state.awaitingApproval()).toBe(false);
    expect(state.canApprove()).toBe(false);
    dispose();
  });

  it("exposes composer placeholder during approval gate", () => {
    const { state, dispose } = createBlueprintState();
    expect(state.composerPlaceholder()).toBe(
      "Request changes here — approve on the blueprint card",
    );
    dispose();
  });

  it("passes full choice_transitions array from host ui", () => {
    const { state, dispose } = createBlueprintState({
      catalogRun: () =>
        ({
          ...planRun,
          ui: {
            human_approval_awaiting: true,
            choice_transitions: [
              { id: "deepen", label: "Deepen research", armed: true },
              { id: "critique", label: "Run critique", armed: false },
            ],
          },
        }) as WorkflowRun,
    });
    expect(state.choiceTransitions()).toEqual([
      { id: "deepen", label: "Deepen research", armed: true },
      { id: "critique", label: "Run critique", armed: false },
    ]);
    dispose();
  });

  it("keeps the blueprint text through run patches and refreshes it in place", async () => {
    const blueprint = (content: string): Blueprint => ({
      id: "bp-1",
      project_id: "project-1",
      path: BLUEPRINT_PATH,
      title: "Plan",
      content,
      display_content: content,
      tasks: [{ id: "plan-1", title: "Worker leg", files: ["**/*"], default: true }],
      status: "draft",
      version: 1,
      updated_at: "2025-01-01T00:00:00Z",
    });
    let resolveRevised: (plan: Blueprint) => void = () => {};
    const getBlueprint = vi
      .fn<() => Promise<Blueprint>>()
      .mockResolvedValueOnce(blueprint("# Plan\n"))
      .mockImplementationOnce(
        () => new Promise<Blueprint>((resolve) => { resolveRevised = resolve; }),
      );
    mocks.client = stubClient({ getBlueprint, listBlueprints: listBlueprintAtPath() });
    const [run, setRun] = createSignal<WorkflowRun | null>(
      { ...planRun, ui: { ...planUi, plan_revision_at: "r1" } } as WorkflowRun,
    );
    const { state, dispose } = createBlueprintState({
      catalogRun: run,
      appStore: minimalStore({
        currentSession: {
          id: "sess-1",
          project_id: "project-1",
        } as AppStore["state"]["currentSession"],
      }),
    });
    try {
      expect(state.blueprintLoadingFor(BLUEPRINT_PATH)).toBe(true);
      await vi.waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# Plan\n"));
      expect(state.blueprintLoadingFor(BLUEPRINT_PATH)).toBe(false);

      // Run updates preserve the loaded blueprint text.
      setRun({ ...run()!, revision: 2 } as WorkflowRun);
      await Promise.resolve();
      expect(getBlueprint).toHaveBeenCalledTimes(1);
      expect(state.blueprintLoadingFor(BLUEPRINT_PATH)).toBe(false);
      expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# Plan\n");

      // A revision refetches; the current text stays up until the new one lands,
      // and tasksMissing stays false during the refresh.
      setRun({ ...run()!, ui: { ...planUi, plan_revision_at: "r2" } } as WorkflowRun);
      await vi.waitFor(() => expect(getBlueprint).toHaveBeenCalledTimes(2));
      expect(state.blueprintLoadingFor(BLUEPRINT_PATH)).toBe(false);
      expect(state.blueprintTasksMissingFor(BLUEPRINT_PATH)).toBe(false);
      expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# Plan\n");
      resolveRevised(blueprint("# Plan v2\n"));
      await vi.waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# Plan v2\n"));

      // The record outlives its run; an old plan not awaiting approval never reports tasksMissing.
      setRun(null);
      await Promise.resolve();
      expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# Plan v2\n");
      expect(state.blueprintTasksMissingFor(BLUEPRINT_PATH)).toBe(false);
      expect(state.blueprintLoadingFor(BLUEPRINT_PATH)).toBe(false);
    } finally {
      dispose();
    }
  });

  it("follows the run blueprint_path when the host retargets", () => {
    const nextPath = overlayRel("blueprints", "ship-it.md");
    const [run, setRun] = createSignal<WorkflowRun | null>(planRun);
    const { state, dispose } = createBlueprintState({
      catalogRun: run,
      appStore: minimalStore({
        currentSession: {
          id: "sess-1",
          project_id: "project-1",
        } as AppStore["state"]["currentSession"],
      }),
    });
    expect(state.selectedBlueprintPath()).toBe(BLUEPRINT_PATH);
    flush(() => setRun({ ...planRun, blueprint_path: nextPath } as WorkflowRun));
    expect(state.selectedBlueprintPath()).toBe(nextPath);
    dispose();
  });

  it("opens the workspace when the run reaches the ask", () => {
    const [run, setRun] = createSignal<WorkflowRun | null>({
      ...planRun,
      ui: { human_approval_awaiting: false },
    } as WorkflowRun);
    const { state, dispose } = createBlueprintState({
      catalogRun: run,
      appStore: minimalStore({
        currentSession: {
          id: "sess-1",
          project_id: "project-1",
        } as AppStore["state"]["currentSession"],
      }),
    });
    expect(state.reviewOpen()).toBe(false);
    flush(() => setRun({ ...planRun, ui: { human_approval_awaiting: true } } as WorkflowRun));
    expect(state.reviewOpen()).toBe(true);
    expect(state.reviewView()).toBe("preview");
    dispose();
  });

  // An existing ask opens its blueprint after remount.
  it("opens the workspace for an ask that was already waiting", () => {
    const { state, dispose } = createBlueprintState();
    expect(state.reviewOpen()).toBe(true);
    dispose();
  });

  it("does not put the same ask up twice after it is closed", () => {
    const first = createBlueprintState();
    expect(first.state.reviewOpen()).toBe(true);
    flush(() => first.state.closeReview());
    first.dispose();

    // A remount — a stage crossfade, or a trip to Files and back.
    const second = createBlueprintState();
    expect(second.state.reviewOpen()).toBe(false);
    second.dispose();
  });

  it("puts a revised blueprint up again — it is a new ask", () => {
    const first = createBlueprintState({
      catalogRun: () =>
        ({ ...planRun, ui: { ...planUi, plan_revision_at: "r1" } }) as WorkflowRun,
    });
    expect(first.state.reviewOpen()).toBe(true);
    flush(() => first.state.closeReview());
    first.dispose();

    const second = createBlueprintState({
      catalogRun: () =>
        ({ ...planRun, ui: { ...planRun.ui, plan_revision_at: "r2" } }) as WorkflowRun,
    });
    expect(second.state.reviewOpen()).toBe(true);
    second.dispose();
  });

  it("openReview carries the requested initial Files markdown view", () => {
    const { state, dispose } = createBlueprintState();
    flush(() => state.openReview({ view: "code" }));
    expect(state.reviewOpen()).toBe(true);
    expect(state.reviewView()).toBe("code");
    flush(() => state.closeReview());
    expect(state.reviewOpen()).toBe(false);
    dispose();
  });

  it("transfers the open blueprint to Files and closes the review host", () => {
    resetFilesTreeWindowStateForTests();
    const onOpenFiles = vi.fn();
    const { state, dispose } = createBlueprintState({ onOpenFiles });
    flush(() => state.openReview({ view: "code" }));
    expect(state.selectedBlueprintPath()).toBe(BLUEPRINT_PATH);
    flush(() => state.openInFiles());
    expect(state.reviewOpen()).toBe(false);
    expect(filesTreeCollapsed()).toBe(true);
    expect(onOpenFiles).toHaveBeenCalledOnce();
    resetFilesTreeWindowStateForTests();
    dispose();
  });

  it("blocks approval while the Files buffer has unsaved edits until saved and reloaded", async () => {
    resetProjectFilesForTests();
    const key = openFilesBuffer("project-1", {
      rootId: "root-1",
      rootLabel: "repo",
      path: BLUEPRINT_PATH,
      intent: "permanent",
    });
    applyFilesBufferLoad("project-1", key, {
      file_id: "",
      version_id: "",
      workspace_id: "workspace-1",
      workspace_kind: "project",
      root_id: "root-1",
      path: BLUEPRINT_PATH,
      content: "# Original\n",
      sha256: "sha-before",
      encoding: "utf-8",
      writable: true,
      over_limit: false,
      binary: false,
      size_bytes: 11,
    });
    applyFilesBufferEditorDocument("project-1", key, {
      encoding: "utf-8",
      fileId: "file-1",
      documentId: "document-1",
      revision: 1,
      diverged: false,
      absent: false,
      heldAgentVersionId: null,
      localGeneration: 1, dirty: false,
      baseSha256: "sha-before",
      eol: "lf",
      baseEol: "lf",
      mixedEol: false,
      baseMixedEol: false,
      sizeBytes: 11,
    });
    applyFilesBufferDraft("project-1", key, "# Edited\n");
    let serverContent = "# Original\n";
    const order: string[] = [];
    const host = new DocumentFixture("# Original\n", { path: BLUEPRINT_PATH, base_sha256: "sha-before" });
    const client = stubClient({
      openEditorDocument: async () => host.snapshot(),
      syncEditorDocument: host.sync,
      submitEditorDocumentUpdate: host.submit,
      leaveEditorDocument: async () => undefined,
      createEditorDocumentSnapshot: async () => host.snapshot(),
      saveEditorDocument: vi.fn(async () => {
        order.push("save");
        const savedText = host.text.toString();
        host.wire.base_content = savedText;
        host.wire.base_sha256 = "sha-after";
        host.wire.dirty = false;
        host.wire.revision++;
        serverContent = savedText;
        return host.snapshot();
      }),
      listBlueprints: listBlueprintAtPath(),
      getBlueprint: vi.fn(async () => ({
        id: "bp-1",
        path: BLUEPRINT_PATH,
        title: "Plan",
        content: serverContent,
        display_content: serverContent,
        tasks: [{ id: "plan-1", title: "Worker leg", files: ["**/*"], default: true }],
        status: "draft",
        updated_at: "2025-01-01T00:00:00Z",
      })),
      approveBlueprint: vi.fn(async () => {
        order.push("approve");
        return {};
      }),
    });
    mocks.client = client;
    const appStore = minimalStore({
      currentSession: {
        id: "sess-1",
        project_id: "project-1",
      } as AppStore["state"]["currentSession"],
    });
    const projects = [
      {
        id: "project-1",
        roots: [
          {
            id: "root-1",
            path: "/repo",
            is_primary: true,
          },
        ],
      },
    ] as Project[];
    const errors: unknown[] = [];
    const { state, dispose } = createBlueprintState({
      appStore,
      projects,
      clientOrThrow: () => client,
      withWorkflow: (fn) => void fn().catch((err) => errors.push(err)),
    });

    await vi.waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# Original\n"));
    connectFilesEditorDocuments("project-1", () => client, () => "sess-1");
    await resolveEditorDocument("project-1", projectFilesState("project-1").byKey[key]!);
    editorReplica("document-1")!.replaceLocal("# Edited\n");
    applyFilesBufferDraft("project-1", key, "# Edited\n");

    // Unsaved draft blocks approval with a Save-only message and never saves-and-approves in one click.
    expect(state.reviewTasksStale()).toBe(true);
    expect(state.reviewTasksStaleMessage()).toBe(
      "Tasks do not match your unsaved edits. Save before approving.",
    );
    expect(state.reviewCanApprove()).toBe(false);
    expect(state.reviewApprovalDecision()).toEqual({
      allowed: false,
      reason: "unsaved_draft",
      message: "Tasks do not match your unsaved edits. Save before approving.",
    });
    state.approve();
    await vi.waitFor(() => expect(errors).toHaveLength(1));
    expect(String(errors[0])).toContain("Save before approving");
    expect(String(errors[0])).not.toMatch(/reload/i);
    expect(order).toEqual([]);
    expect(client.approveBlueprint).not.toHaveBeenCalled();

    // Explicit save + server reload refreshes tasks and re-enables approval.
    expect(await state.savePendingEdits()).toBe(true);
    await vi.waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# Edited\n"));
    expect(state.reviewTasksStale()).toBe(false);
    expect(state.reviewCanApprove()).toBe(true);
    state.approve();
    await vi.waitFor(() => expect(client.approveBlueprint).toHaveBeenCalledOnce());
    expect(order.slice(0, 2)).toEqual(["save", "approve"]);
    dispose();
  });

  it("blocks approval when the server response omits both tasks and tasks_error", async () => {
    const approveBlueprint = vi.fn(async () => ({}));
    const client = stubClient({
      listBlueprints: listBlueprintAtPath(),
      getBlueprint: vi.fn(async () => ({
        id: "bp-1",
        path: BLUEPRINT_PATH,
        title: "Legacy plan",
        content: "# Legacy\n",
        status: "draft",
        updated_at: "2025-01-01T00:00:00Z",
      })),
      approveBlueprint,
    });
    mocks.client = client;
    const errors: unknown[] = [];
    const { state, dispose } = createBlueprintState({
      appStore: minimalStore({
        currentSession: {
          id: "sess-1",
          project_id: "project-1",
        } as AppStore["state"]["currentSession"],
      }),
      projects: [
        {
          id: "project-1",
          roots: [{ id: "root-1", path: "/repo", is_primary: true }],
        },
      ] as Project[],
      clientOrThrow: () => client,
      withWorkflow: (fn) => void fn().catch((err) => errors.push(err)),
    });

    await vi.waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# Legacy\n"));
    expect(state.blueprintTasksMissingFor(BLUEPRINT_PATH)).toBe(true);
    expect(state.inlineApprovalFor(BLUEPRINT_PATH)).toBe("blocked");
    expect(state.inlineApprovalDecisionFor(BLUEPRINT_PATH)).toMatchObject({
      allowed: false,
      reason: "tasks_missing",
    });
    expect(state.reviewCanApprove()).toBe(false);
    expect(state.reviewApprovalDecision()).toMatchObject({
      allowed: false,
      reason: "tasks_missing",
    });

    state.approve(BLUEPRINT_PATH, { reviewedContent: "# Legacy\n" });
    await vi.waitFor(() => expect(errors).toHaveLength(1));
    expect(String(errors[0])).toMatch(/tasks are unavailable/i);
    expect(approveBlueprint).not.toHaveBeenCalled();
    dispose();
  });

  it("cannot approve while the run revision is not in hand", () => {
    const { state, dispose } = createBlueprintState({
      catalogRun: () => ({ ...planRun, revision: 0 }) as WorkflowRun,
    });
    expect(state.awaitingApproval()).toBe(true);
    expect(state.canApprove()).toBe(false);
    dispose();
  });

  it("refreshes workflow state and keeps review open on approve stale-review conflict", async () => {
    const errors: unknown[] = [];
    const refreshedRun = { ...planRun, revision: 2 } as WorkflowRun;
    const setWorkflowState = vi.fn();
    let getCount = 0;
    const client = stubClient({
      listBlueprints: listBlueprintAtPath(),
      getBlueprint: vi.fn(async () => {
        getCount++;
        const content = getCount === 1 ? "# Plan A\n" : "# Plan B\n";
        return {
          id: "bp-1",
          path: BLUEPRINT_PATH,
          title: "Plan",
          content,
          display_content: content,
          tasks: [{ id: "plan-1", title: "Worker leg", files: ["**/*"], default: true }],
          status: "draft",
          updated_at: "2025-01-01T00:00:00Z",
        };
      }),
      approveBlueprint: vi.fn(async () => {
        throw new LycaonApiError("workflow run revision mismatch", 409, "workflow_revision_conflict");
      }),
      getActiveWorkflowRun: vi.fn(async () => refreshedRun),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [refreshedRun] })),
      listWorkflows: vi.fn(async () => planCatalog),
    });
    mocks.client = client;
    const appStore = {
      state: {
        messages: [],
        workflowRuns: [],
        sessionViewEpoch: 1,
        workflowEventEpoch: 1,
        workflowCatalog: planCatalog,
        blueprints: [],
        currentSession: { id: "sess-1", project_id: "project-1" },
      },
      actions: { reportError: vi.fn(), setWorkflowState, setWorkflowCatalog: vi.fn() },
    } as unknown as AppStore;
    const { state, dispose } = createBlueprintState({
      appStore,
      clientOrThrow: () => client,
      withWorkflow: (fn) => void fn().catch((err) => errors.push(err)),
    });

    await vi.waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# Plan A\n"));
    flush(() => state.openReview());
    state.approve(BLUEPRINT_PATH, { reviewedContent: "# Plan A\n" });
    await vi.waitFor(() => expect(errors).toHaveLength(1));
    expect(errors[0]).not.toBeInstanceOf(LycaonApiError);
    expect(setWorkflowState).toHaveBeenCalledWith(
      "sess-1",
      1,
      expect.objectContaining({ activeWorkflowRun: refreshedRun, workflowRuns: [refreshedRun] }),
    );
    expect(state.reviewOpen()).toBe(true);
    expect(client.approveBlueprint).toHaveBeenCalledOnce();
    await vi.waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# Plan B\n"));
    dispose();
  });

  it.each([
    { name: "reports a stale approval after the review was closed and opened again", replaced: false },
    { name: "leaves another run alone when the approval of the run before it is refused", replaced: true },
  ])("$name", async ({ replaced }) => {
    const errors: unknown[] = [];
    const [run, setRun] = createSignal<WorkflowRun>(planRun);
    let refuse!: (reason: unknown) => void;
    const setWorkflowState = vi.fn();
    const blueprint = {
      id: "bp-1", path: BLUEPRINT_PATH, title: "Plan", content: "# Plan A\n", display_content: "# Plan A\n",
      tasks: [{ id: "plan-1", title: "Worker leg", files: ["**/*"], default: true }],
      status: "draft" as const, updated_at: "2025-01-01T00:00:00Z",
    };
    const client = stubClient({
      listBlueprints: listBlueprintAtPath(),
      getBlueprint: vi.fn(async () => blueprint),
      approveBlueprint: vi.fn(() => new Promise<never>((_resolve, reject) => { refuse = reject; })),
      getActiveWorkflowRun: vi.fn(async () => run()),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [run()] })),
      listWorkflows: vi.fn(async () => planCatalog),
    });
    mocks.client = client;
    const settled = vi.fn();
    const { state, dispose } = createBlueprintState({
      appStore: {
        state: {
          messages: [], workflowRuns: [], sessionViewEpoch: 1, workflowEventEpoch: 1,
          workflowCatalog: planCatalog, blueprints: [], currentSession: { id: "sess-1", project_id: "project-1" },
        },
        actions: { reportError: vi.fn(), setWorkflowState, setWorkflowCatalog: vi.fn() },
      } as unknown as AppStore,
      catalogRun: run,
      clientOrThrow: () => client,
      withWorkflow: (fn) => void fn().catch((err) => errors.push(err)).finally(settled),
    });
    try {
      await vi.waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# Plan A\n"));
      flush(() => state.openReview());
      state.approve(BLUEPRINT_PATH, { reviewedContent: "# Plan A\n" });
      await vi.waitFor(() => expect(client.approveBlueprint).toHaveBeenCalledOnce());
      if (replaced) {
        flush(() => setRun({ ...planRun, id: "run-2" }));
      } else {
        flush(() => state.closeReview());
        flush(() => state.openReview());
      }

      refuse(new LycaonApiError("workflow run revision mismatch", 409, "workflow_revision_conflict"));
      await vi.waitFor(() => expect(settled).toHaveBeenCalledOnce());
      flush();

      expect(errors).toHaveLength(replaced ? 0 : 1);
      expect(setWorkflowState).toHaveBeenCalledTimes(replaced ? 0 : 1);
      expect(state.blueprintChangedWarning()).toBe(!replaced);
    } finally {
      dispose();
    }
  });

  it("refreshes workflow state and keeps review open on choice-transition stale-review conflict", async () => {
    const errors: unknown[] = [];
    const refreshedRun = {
      ...planRun,
      revision: 2,
      ui: {
        human_approval_awaiting: true,
        choice_transitions: [{ id: "critique", label: "Run critique", armed: false }],
      },
    } as WorkflowRun;
    const setWorkflowState = vi.fn();
    const client = stubClient({
      fireWorkflowTransition: vi.fn(async () => {
        throw new LycaonApiError("workflow run revision mismatch", 409, "workflow_revision_conflict");
      }),
      getActiveWorkflowRun: vi.fn(async () => refreshedRun),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [refreshedRun] })),
      listWorkflows: vi.fn(async () => planCatalog),
    });
    const appStore = {
      state: {
        messages: [],
        workflowRuns: [],
        sessionViewEpoch: 1,
        workflowEventEpoch: 1,
        workflowCatalog: planCatalog,
        blueprints: [],
        currentSession: { id: "sess-1", project_id: "project-1" },
      },
      actions: { reportError: vi.fn(), setWorkflowState, setWorkflowCatalog: vi.fn() },
    } as unknown as AppStore;
    const { state, dispose } = createBlueprintState({
      appStore,
      catalogRun: () =>
        ({
          ...planRun,
          ui: {
            human_approval_awaiting: true,
            choice_transitions: [{ id: "critique", label: "Run critique", armed: true }],
          },
        }) as WorkflowRun,
      clientOrThrow: () => client,
      withWorkflow: (fn) => void fn().catch((err) => errors.push(err)),
    });

    flush(() => state.openReview());
    state.fireChoiceTransition("critique");
    await vi.waitFor(() => expect(errors).toHaveLength(1));
    expect(errors[0]).not.toBeInstanceOf(LycaonApiError);
    expect(setWorkflowState).toHaveBeenCalledWith(
      "sess-1",
      1,
      expect.objectContaining({ activeWorkflowRun: refreshedRun, workflowRuns: [refreshedRun] }),
    );
    expect(state.reviewOpen()).toBe(true);
    expect(client.fireWorkflowTransition).toHaveBeenCalledOnce();
    dispose();
  });

  it("hides choice arms when not awaiting approval", () => {
    const { state, dispose } = createBlueprintState({
      catalogRun: () =>
        ({
          ...planRun,
          ui: {
            human_approval_awaiting: false,
            choice_transitions: [{ id: "critique", label: "Run critique", armed: true }],
          },
        }) as WorkflowRun,
    });
    expect(state.choiceTransitions()).toEqual([]);
    dispose();
  });

  it("invalidates readiness and refetches when plan_revision_at transitions from missing to known or run changes", async () => {
    let resolveSecond!: (value: { path: string; title: string; content: string; tasks: { id: string; title: string; files: string[]; default: boolean }[] }) => void;
    const listBlueprints = vi.fn().mockResolvedValue([{ id: "bp-1", path: BLUEPRINT_PATH }]);
    const getBlueprint = vi.fn()
      .mockResolvedValueOnce({ id: "bp-1", path: BLUEPRINT_PATH, title: "Plan A", content: "# Plan A\n", tasks: [{ id: "t1", title: "Task 1", files: ["**/*"], default: true }] })
      .mockImplementationOnce(() => new Promise((resolve) => { resolveSecond = resolve; }));
    mocks.client = stubClient({ listBlueprints, getBlueprint } as never);

    const [run, setRun] = createSignal<WorkflowRun>({
      ...planRun,
      id: "run-1",
      ui: { ...planUi, plan_revision_at: undefined },
    } as WorkflowRun);
    const { state, dispose } = createBlueprintState({
      catalogRun: run,
      appStore: minimalStore({
        currentSession: {
          id: "sess-1",
          project_id: "project-1",
        } as AppStore["state"]["currentSession"],
      }),
    });
    await vi.waitFor(() => expect(state.inlineApprovalFor(BLUEPRINT_PATH)).toBe("ready"));
    expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# Plan A\n");

    // First valid plan_revision_at stamp arrives without remount: old read must not stay ready.
    flush(() => setRun({
      ...planRun,
      id: "run-1",
      ui: { ...planUi, plan_revision_at: "2026-12-30T01:00:00Z" },
    } as WorkflowRun));
    expect(state.inlineApprovalFor(BLUEPRINT_PATH)).toBe("blocked");
    await vi.waitFor(() => expect(getBlueprint).toHaveBeenCalledTimes(2));

    resolveSecond({ path: BLUEPRINT_PATH, title: "Plan B", content: "# Plan B\n", tasks: [{ id: "t1", title: "Task 1", files: ["**/*"], default: true }] });
    await vi.waitFor(() => expect(state.inlineApprovalFor(BLUEPRINT_PATH)).toBe("ready"));
    expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# Plan B\n");
    dispose();
  });

  it("refuses modal approval when the review modal has no bound document buffer", async () => {
    resetProjectFilesForTests();
    const fireWorkflowTransition = vi.fn();
    mocks.client = stubClient({
      listBlueprints: vi.fn().mockResolvedValue([{ id: "bp-1", path: BLUEPRINT_PATH }]),
      getBlueprint: vi.fn().mockResolvedValue({ id: "bp-1", path: BLUEPRINT_PATH, title: "Cached", content: "# Cached\n", tasks: [{ id: "t1", title: "Task 1", files: ["**/*"], default: true }] }),
      fireWorkflowTransition,
    } as never);
    const errors: unknown[] = [];
    const { state, dispose } = createBlueprintState({
      appStore: minimalStore({
        currentSession: {
          id: "sess-1",
          project_id: "project-1",
        } as AppStore["state"]["currentSession"],
      }),
      withWorkflow: (fn) => void fn().catch((err) => errors.push(err)),
    });
    await vi.waitFor(() => expect(state.inlineApprovalFor(BLUEPRINT_PATH)).toBe("ready"));
    flush(() => state.openReview());
    state.approve();
    await vi.waitFor(() => expect(errors).toHaveLength(1));
    expect(String(errors[0])).toMatch(/unavailable/i);
    expect(fireWorkflowTransition).not.toHaveBeenCalled();
    dispose();
  });

  it("returns the last-finished version across three revisions even when an earlier key is re-read", async () => {
    const listBlueprints = vi.fn().mockResolvedValue([{ id: "bp-1", path: BLUEPRINT_PATH }]);
    const getBlueprint = vi.fn()
      .mockResolvedValueOnce({ id: "bp-1", path: BLUEPRINT_PATH, title: "Plan V1", content: "# V1\n", tasks: [{ id: "t1", title: "Task 1", files: ["**/*"], default: true }] })
      .mockResolvedValueOnce({ id: "bp-1", path: BLUEPRINT_PATH, title: "Plan V2", content: "# V2\n", tasks: [{ id: "t1", title: "Task 1", files: ["**/*"], default: true }] })
      .mockResolvedValueOnce({ id: "bp-1", path: BLUEPRINT_PATH, title: "Plan V3", content: "# V3\n", tasks: [{ id: "t1", title: "Task 1", files: ["**/*"], default: true }] })
      .mockResolvedValueOnce({ id: "bp-1", path: BLUEPRINT_PATH, title: "Plan V1 Refresh", content: "# V1 Refresh\n", tasks: [{ id: "t1", title: "Task 1", files: ["**/*"], default: true }] });
    mocks.client = stubClient({ listBlueprints, getBlueprint } as never);

    const [run, setRun] = createSignal<WorkflowRun | null>({
      ...planRun,
      id: "run-1",
      ui: { ...planUi, plan_revision_at: "2026-12-30T01:00:00Z" },
    } as WorkflowRun);
    const { state, dispose } = createBlueprintState({
      catalogRun: run,
      appStore: minimalStore({
        currentSession: {
          id: "sess-1",
          project_id: "project-1",
        } as AppStore["state"]["currentSession"],
      }),
    });

    // Read V1, V2, V3 in order (Map insertion order is V1, V2, V3).
    await vi.waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# V1\n"));
    flush(() => setRun({ ...planRun, id: "run-1", ui: { ...planUi, plan_revision_at: "2026-12-30T02:00:00Z" } } as WorkflowRun));
    await vi.waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# V2\n"));
    flush(() => setRun({ ...planRun, id: "run-1", ui: { ...planUi, plan_revision_at: "2026-12-30T03:00:00Z" } } as WorkflowRun));
    await vi.waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# V3\n"));

    // Re-read V1 key (which stays first in Map insertion order, but finishes last).
    flush(() => setRun({ ...planRun, id: "run-1", ui: { ...planUi, plan_revision_at: "2026-12-30T01:00:00Z" } } as WorkflowRun));
    await vi.waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# V1 Refresh\n"));

    // After the run ends (catalogRun becomes null), displayValueFor falls back to latestReadValue,
    // which must return the last-finished read ("# V1 Refresh\n"), not Map-last ("# V3\n").
    flush(() => setRun(null));
    expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe("# V1 Refresh\n");
    dispose();
  });
});
