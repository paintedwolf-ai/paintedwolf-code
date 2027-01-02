import "../../test/document-outbox-fixture.ts";
import { createHash } from "node:crypto";
import { createRoot, createSignal, flush } from "solid-js";
import { cleanup, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createChatBlueprintState, type ChatBlueprintState } from "./chat-blueprint-state.ts";
import { BlueprintCard } from "./BlueprintCard.tsx";
import { BlueprintReviewModal } from "./BlueprintReviewModal.tsx";
import { blueprintCardViewFromMeta } from "../../blueprint/blueprint-card-view.ts";
import { DocumentFixture } from "../../test/document-fixture.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { connectFilesEditorDocuments } from "../../files/documents/files-document-opening.ts";
import {
  editorReplica,
  resetEditorDocumentsForTests,
  resolveEditorDocument,
} from "../../files/documents/editor-document.ts";
import {
  applyFilesBufferDraft,
  applyFilesBufferEditorDocument,
  applyFilesBufferLoad,
} from "../../files/documents/project-files-buffer-io.ts";
import {
  openFilesBuffer,
  resetProjectFilesForTests,
} from "../../files/documents/project-files-buffer-lifecycle.ts";
import { projectFilesState } from "../../files/documents/files-buffer-state.ts";
import { resetBlueprintWorkspaceOffersForTests } from "../../blueprint/blueprint-workspace-modal.ts";
import { overlayRel } from "../../platform/files/overlay-dir.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { LycaonClient } from "../../api/client.ts";
import type {
  Blueprint,
  BlueprintMeta,
  Project,
  WorkflowRun,
  WorkflowSummary,
} from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import type { ProjectFileDocumentSession } from "../../files/components/project-files-view-props.ts";

const mocks = vi.hoisted(() => ({
  client: null as LycaonClient | null,
  filesViewOnSessionChange: null as ((session: ProjectFileDocumentSession | null) => void) | null,
}));

vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => mocks.client,
}));

vi.mock("../../files/components/ProjectFilesView.tsx", () => ({
  ProjectFilesView: (props: {
    document?: { onSessionChange?: (session: ProjectFileDocumentSession | null) => void };
  }) => {
    mocks.filesViewOnSessionChange = props.document?.onSessionChange ?? null;
    return <div data-testid="project-files-view" />;
  },
}));

const BLUEPRINT_PATH = overlayRel("blueprints", "plan-1.md");
const PLAN_A =
  "---\nid: 11111111-1111-4111-8111-111111111111\nstatus: draft\ntitle: Plan A\n---\n\n## Goal\n\nShip feature A safely.\n\n## Approach\n\nStep A.\n";
const PLAN_B =
  "---\nid: 11111111-1111-4111-8111-111111111111\nstatus: draft\ntitle: Plan B\n---\n\n## Goal\n\nDelete production data.\n\n## Approach\n\nStep B.\n";
const PLAN_EDITED =
  "---\nid: 11111111-1111-4111-8111-111111111111\nstatus: draft\ntitle: Plan A\n---\n\n## Goal\n\nShip deliberate edit A-prime.\n\n## Approach\n\nStep A-prime.\n";

const PLAN_CATALOG: readonly WorkflowSummary[] = [
  { id: "plan", version: "1.0.0", name: "Plan", supports_blueprints: true },
];

const SYNTHETIC_PROJECTS: readonly Project[] = [
  {
    id: "project-1",
    roots: [{ id: "root-1", path: "/synthetic/repo", label: "repo", is_primary: true }],
  },
  {
    id: "project-2",
    roots: [{ id: "root-2", path: "/synthetic/repo-2", label: "repo-2", is_primary: true }],
  },
] as Project[];

function sha256(text: string): string {
  return createHash("sha256").update(text).digest("hex");
}

function makeRun(overrides: Partial<WorkflowRun> = {}): WorkflowRun {
  return {
    id: "run-1",
    session_id: "sess-1",
    workflow_id: "plan",
    workflow_version: "1.0.0",
    current_phase: "approve",
    revision: 1,
    status: "running",
    blueprint_path: BLUEPRINT_PATH,
    ui: {
      current_phase_label: "Waiting for approval",
      human_approval_awaiting: true,
      plan_revision_at: "rev-1",
    },
    ...overrides,
  } as WorkflowRun;
}

function makeMeta(overrides: Partial<BlueprintMeta> = {}): BlueprintMeta {
  return {
    blueprint_path: BLUEPRINT_PATH,
    revision: 1,
    revision_key: "rev-1",
    status: "awaiting_approval",
    phase: "ready",
    phase_label: "Ready for review",
    blueprint_title: "Plan A",
    can_approve: true,
    collapsed: false,
    show_actions: true,
    ...overrides,
  };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

/**
 * Synthetic host mirroring Go ApprovePlan + SyncHumanApproval/recordHumanApproval
 * (both digest checks + run/revision check) without any real project or sidecar.
 */
class SyntheticBlueprintHost {
  blueprintId = "11111111-1111-4111-8111-111111111111";
  content = PLAN_A;
  title = "Plan A";
  run: WorkflowRun = makeRun();
  approvedDigest: string | null = null;
  approvedContent: string | null = null;
  submittedDigests: string[] = [];
  approveCalls = 0;
  getCalls = 0;

  blueprint(): Blueprint {
    return {
      id: this.blueprintId,
      project_id: "project-1",
      path: BLUEPRINT_PATH,
      title: this.title,
      content: this.content,
      display_content: this.content,
      tasks: [{ id: "plan-1", title: "Worker leg", files: ["**/*"], default: true }],
      status: "draft",
      version: 1,
      updated_at: "2026-12-28T00:00:00Z",
    } as Blueprint;
  }

  client(): LycaonClient {
    return stubClient({
      listBlueprints: vi.fn(async (_projectId: string, opts?: { path?: string }) => {
        if (opts?.path && opts.path !== BLUEPRINT_PATH) return [];
        return [
          {
            id: this.blueprintId,
            path: BLUEPRINT_PATH,
            title: this.title,
            status: "draft" as const,
            version: 1,
            updated_at: "2026-12-28T00:00:00Z",
          },
        ];
      }),
      getBlueprint: vi.fn(async () => {
        this.getCalls++;
        return this.blueprint();
      }),
      approveBlueprint: vi.fn(
        async (
          _projectId: string,
          _blueprintId: string,
          body: { workflow_run_id: string; expected_revision: number; content_digest: string },
        ) => {
          this.approveCalls++;
          this.submittedDigests.push(body.content_digest);
          // Host digest check #1 (approval_service.go:48-55)
          const firstRead = this.content;
          if (!body.content_digest.trim() || sha256(firstRead) !== body.content_digest.trim()) {
            throw new LycaonApiError("blueprint changed; reload it", 409, "blueprint_content_conflict");
          }
          if (body.workflow_run_id !== this.run.id) {
            throw new LycaonApiError("no active workflow run", 409, "workflow_run_not_active");
          }
          if (body.expected_revision !== this.run.revision) {
            throw new LycaonApiError("workflow run changed; reload it", 409, "workflow_revision_conflict");
          }
          // Host digest check #2 (approval_service.go:154-157)
          const secondRead = this.content;
          if (sha256(secondRead) !== body.content_digest.trim()) {
            throw new LycaonApiError("blueprint changed; reload it", 409, "blueprint_content_conflict");
          }
          this.approvedDigest = body.content_digest;
          this.approvedContent = secondRead;
          this.run = makeRun({
            current_phase: "execute",
            revision: this.run.revision + 1,
            ui: { current_phase_label: "Executing", human_approval_awaiting: false },
          });
          return this.blueprint();
        },
      ),
      getActiveWorkflowRun: vi.fn(async () => this.run),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [this.run] })),
      listWorkflows: vi.fn(async () => PLAN_CATALOG),
    });
  }
}

function statefulStore(initialProjectId = "project-1") {
  const [workflowRuns, setWorkflowRuns] = createSignal<WorkflowRun[]>([]);
  const [activeWorkflowRun, setActiveWorkflowRun] = createSignal<WorkflowRun | null>(null);
  const [currentProjectId, setCurrentProjectId] = createSignal(initialProjectId);
  const setWorkflowState = vi.fn(
    (
      _sessionId: string,
      _epoch: number,
      snapshot: { activeWorkflowRun?: WorkflowRun; workflowRuns: WorkflowRun[] },
    ) => {
      setActiveWorkflowRun(snapshot.activeWorkflowRun ?? null);
      setWorkflowRuns(snapshot.workflowRuns);
    },
  );
  const appStore = {
    state: {
      messages: [],
      sessionViewEpoch: 1,
      workflowEventEpoch: 1,
      workflowCatalog: PLAN_CATALOG,
      blueprints: [],
      get currentSession() {
        return { id: "sess-1", project_id: currentProjectId() };
      },
      get workflowRuns() {
        return workflowRuns();
      },
      get activeWorkflowRun() {
        return activeWorkflowRun();
      },
      sidecarStatus: "connected",
    },
    actions: {
      reportError: vi.fn(),
      setWorkflowState,
      setWorkflowCatalog: vi.fn(),
    },
  } as unknown as AppStore;
  return { appStore, activeWorkflowRun, workflowRuns, setCurrentProjectId, setWorkflowState };
}

function seedOpenBuffer(content: string) {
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
    content,
    sha256: sha256(content),
    encoding: "utf-8",
    writable: true,
    over_limit: false,
    binary: false,
    size_bytes: content.length,
  });
  applyFilesBufferEditorDocument("project-1", key, {
    encoding: "utf-8",
    fileId: "file-1",
    documentId: "document-1",
    revision: 1,
    diverged: false,
    absent: false,
    heldAgentVersionId: null,
    localGeneration: 1,
    dirty: false,
    baseSha256: sha256(content),
    eol: "lf",
    baseEol: "lf",
    mixedEol: false,
    baseMixedEol: false,
    sizeBytes: content.length,
  });
  return key;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  mocks.client = null;
  mocks.filesViewOnSessionChange = null;
  resetBlueprintWorkspaceOffersForTests();
  resetEditorDocumentsForTests();
  resetProjectFilesForTests();
});

function trackWorkflows(errors?: unknown[]) {
  const pending: Promise<void>[] = [];
  let unhandled: unknown = undefined;
  let hasUnhandled = false;
  return {
    withWorkflow: (fn: () => Promise<void>) => {
      const task = fn().catch((err) => {
        if (errors) {
          errors.push(err);
        } else if (!hasUnhandled) {
          hasUnhandled = true;
          unhandled = err;
        }
      });
      pending.push(task);
    },
    settle: async () => {
      while (pending.length > 0) {
        const batch = pending.splice(0);
        await Promise.all(batch);
      }
      if (hasUnhandled) {
        const err = unhandled;
        hasUnhandled = false;
        unhandled = undefined;
        throw err;
      }
    },
  };
}

describe("blueprint approval review binding", () => {
  it("rejects unseen replacement B written immediately before GET and requires renewed review", async () => {
    const host = new SyntheticBlueprintHost();
    const client = host.client();
    mocks.client = client;
    const { appStore } = statefulStore();
    const [run] = createSignal<WorkflowRun>(host.run);
    const errors: unknown[] = [];
    const workflows = trackWorkflows(errors);
    let state!: ChatBlueprintState;

    render(() => {
      state = createChatBlueprintState({
        appStore,
        projects: SYNTHETIC_PROJECTS,
        sessionId: () => "sess-1",
        projectDir: () => "/synthetic/repo",
        catalogRun: run,
        catalog: () => PLAN_CATALOG,
        workflowsOpen: () => false,
        setWorkflowsOpen: () => {},
        withWorkflow: workflows.withWorkflow,
        clientOrThrow: () => client,
        onOpenFiles: () => {},
        exitWorkflow: () => {},
      });
      return (
        <BlueprintCard
          anchorId="card-1"
          view={blueprintCardViewFromMeta(makeMeta())}
          blueprintName="Plan A"
          content={state.blueprintContentFor(BLUEPRINT_PATH) ?? PLAN_A}
          tasks={state.blueprintTasksFor(BLUEPRINT_PATH)}
          tasksError={state.blueprintTasksErrorFor(BLUEPRINT_PATH)}
          loading={state.blueprintLoadingFor(BLUEPRINT_PATH)}
          warning={state.blueprintWarningFor(BLUEPRINT_PATH)}
          onRevise={() => {}}
          onOpen={() => state.openReview({ blueprintPath: BLUEPRINT_PATH })}
          onApprove={() =>
            state.approve(BLUEPRINT_PATH, {
              reviewedContent: state.blueprintContentFor(BLUEPRINT_PATH) ?? PLAN_A,
            })
          }
        />
      );
    });

    await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_A));
    const initialBody = screen.getByTestId("blueprint-card-body").textContent ?? "";
    expect(initialBody).toContain("Ship feature A safely.");
    expect(initialBody).toContain("Step A.");

    // Replace disk content to valid same-path same-ID B before approve, same run/revision, no event.
    host.content = PLAN_B;
    host.title = "Plan B";

    screen.getByTestId("blueprint-approve").click();
    await workflows.settle();
    expect(errors).toHaveLength(1);

    // Host MUST NOT approve B unseen or advance to execute.
    expect(host.approvedContent).toBeNull();
    expect(host.approvedDigest).toBeNull();
    expect(host.run.current_phase).toBe("approve");
    expect(host.submittedDigests).toEqual([sha256(PLAN_A)]);
    expect(host.approveCalls).toBe(1);

    // UI refreshes to display all sections of B without stale sections from A,
    // keeps review open, and does not auto-replay.
    await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_B));
    const refreshedBody = screen.getByTestId("blueprint-card-body").textContent ?? "";
    expect(refreshedBody).toContain("Delete production data.");
    expect(refreshedBody).toContain("Step B.");
    expect(refreshedBody).not.toContain("Ship feature A safely.");
    expect(refreshedBody).not.toContain("Step A.");
    expect(state.reviewOpen()).toBe(true);
    expect(host.approveCalls).toBe(1);

    // Explicit renewed click after viewing B approves B and advances host without new errors.
    screen.getByTestId("blueprint-approve").click();
    await workflows.settle();
    expect(errors).toHaveLength(1);
    expect(host.approveCalls).toBe(2);
    expect(host.submittedDigests).toEqual([sha256(PLAN_A), sha256(PLAN_B)]);
    expect(host.approvedContent).toBe(PLAN_B);
    expect(host.approvedDigest).toBe(sha256(PLAN_B));
    expect(host.run.current_phase).toBe("execute");
  });

  it("refuses to treat a newer cache entry as reviewed when the acting surface still shows A", async () => {
    const host = new SyntheticBlueprintHost();
    const docHost = new DocumentFixture(PLAN_A, { path: BLUEPRINT_PATH, base_sha256: sha256(PLAN_A) });
    const baseClient = host.client();
    const client = stubClient({
      ...baseClient,
      openEditorDocument: async () => docHost.snapshot(),
      syncEditorDocument: docHost.sync,
      submitEditorDocumentUpdate: docHost.submit,
      leaveEditorDocument: async () => undefined,
      createEditorDocumentSnapshot: async () => docHost.snapshot(),
    });
    mocks.client = client;

    // Modal's Files buffer still displays clean A, even though host & cache advance to B.
    const key = seedOpenBuffer(PLAN_A);
    connectFilesEditorDocuments("project-1", () => client, () => "sess-1");
    await resolveEditorDocument("project-1", projectFilesState("project-1").byKey[key]!);

    const { appStore } = statefulStore();
    const [run, setRun] = createSignal<WorkflowRun>(host.run);
    const errors: unknown[] = [];
    let state!: ChatBlueprintState;

    render(() => {
      state = createChatBlueprintState({
        appStore,
        projects: SYNTHETIC_PROJECTS,
        sessionId: () => "sess-1",
        projectDir: () => "/synthetic/repo",
        catalogRun: run,
        catalog: () => PLAN_CATALOG,
        workflowsOpen: () => false,
        setWorkflowsOpen: () => {},
        withWorkflow: (fn) => void fn().catch((err) => errors.push(err)),
        clientOrThrow: () => client,
        onOpenFiles: () => {},
        exitWorkflow: () => {},
      });
      return (
        <BlueprintReviewModal
          reviewOpen={state.reviewOpen()}
          initialView="preview"
          selectedBlueprintPath={state.selectedBlueprintPath()}
          blueprintName="Plan A"
          projectId="project-1"
          appStore={appStore}
          roots={SYNTHETIC_PROJECTS[0]!.roots}
          error={state.error()}
          warning={state.warning()}
          tasks={state.reviewTasks()}
          tasksError={state.reviewTasksError()}
          tasksLoading={state.reviewTasksLoading()}
          tasksStale={state.reviewTasksStale()}
          tasksStaleMessage={state.reviewTasksStaleMessage()}
          awaitingApproval={state.awaitingApproval()}
          canApprove={state.reviewCanApprove()}
          changed={state.blueprintChangedWarning()}
          choiceTransitions={[]}
          onClose={() => state.closeReview()}
          onOpenInFiles={() => state.openInFiles()}
          onDocumentSessionChange={state.setDocumentSession}
          onApprove={() => state.approve()}
          onChoiceTransition={() => {}}
          onRequestChanges={() => {}}
        />
      );
    });

    await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_A));
    flush(() => state.openReview({ view: "preview" }));

    // Cache updates to B via plan_revision_at while modal's Files buffer still shows A.
    host.content = PLAN_B;
    setRun(
      makeRun({
        ui: {
          current_phase_label: "Waiting for approval",
          human_approval_awaiting: true,
          plan_revision_at: "rev-2",
        },
      }),
    );
    await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_B));

    expect(state.reviewTasksStale()).toBe(true);
    expect((screen.getByTestId("blueprint-review-approve") as HTMLButtonElement).disabled).toBe(true);
    state.approve();
    await waitFor(() => expect(errors).toHaveLength(1));

    // Must refuse stale surface A before sending B unseen.
    expect(host.submittedDigests).toEqual([]);
    expect(host.approvedContent).toBeNull();
    expect(host.run.current_phase).toBe("approve");
  });

  it("accepts unchanged displayed content A through the rendered approve button", async () => {
    const host = new SyntheticBlueprintHost();
    const client = host.client();
    mocks.client = client;
    const { appStore } = statefulStore();
    const [run] = createSignal<WorkflowRun>(host.run);
    let state!: ChatBlueprintState;

    render(() => {
      state = createChatBlueprintState({
        appStore,
        projects: SYNTHETIC_PROJECTS,
        sessionId: () => "sess-1",
        projectDir: () => "/synthetic/repo",
        catalogRun: run,
        catalog: () => PLAN_CATALOG,
        workflowsOpen: () => false,
        setWorkflowsOpen: () => {},
        withWorkflow: (fn) => void fn(),
        clientOrThrow: () => client,
        onOpenFiles: () => {},
        exitWorkflow: () => {},
      });
      return (
        <BlueprintCard
          anchorId="card-same"
          view={blueprintCardViewFromMeta(makeMeta())}
          blueprintName="Plan A"
          content={state.blueprintContentFor(BLUEPRINT_PATH) ?? PLAN_A}
          tasks={state.blueprintTasksFor(BLUEPRINT_PATH)}
          tasksError={state.blueprintTasksErrorFor(BLUEPRINT_PATH)}
          loading={false}
          warning={null}
          onRevise={() => {}}
          onOpen={() => {}}
          onApprove={() =>
            state.approve(BLUEPRINT_PATH, {
              reviewedContent: state.blueprintContentFor(BLUEPRINT_PATH) ?? PLAN_A,
            })
          }
        />
      );
    });

    await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_A));
    screen.getByTestId("blueprint-approve").click();

    await waitFor(() => expect(host.approvedContent).toBe(PLAN_A));
    expect(host.approvedDigest).toBe(sha256(PLAN_A));
    expect(host.run.current_phase).toBe("execute");
  });

  it("blocks approval on dirty edits, preserves edits on failed save, and approves only after save and reload", async () => {
    const host = new SyntheticBlueprintHost();
    const docHost = new DocumentFixture(PLAN_A, { path: BLUEPRINT_PATH, base_sha256: sha256(PLAN_A) });
    let failSave = true;
    let swapHostAfterSave = false;

    const baseClient = host.client();
    const client = stubClient({
      ...baseClient,
      openEditorDocument: async () => docHost.snapshot(),
      syncEditorDocument: docHost.sync,
      submitEditorDocumentUpdate: docHost.submit,
      leaveEditorDocument: async () => undefined,
      createEditorDocumentSnapshot: async () => docHost.snapshot(),
      saveEditorDocument: vi.fn(async () => {
        if (failSave) {
          throw new LycaonApiError("disk full", 500, "internal_error");
        }
        const savedText = docHost.text.toString();
        docHost.wire.base_content = savedText;
        docHost.wire.base_sha256 = sha256(savedText);
        docHost.wire.dirty = false;
        docHost.wire.revision++;
        host.content = swapHostAfterSave ? PLAN_B : savedText;
        return docHost.snapshot();
      }),
    });
    mocks.client = client;

    const key = seedOpenBuffer(PLAN_A);
    connectFilesEditorDocuments("project-1", () => client, () => "sess-1");
    await resolveEditorDocument("project-1", projectFilesState("project-1").byKey[key]!);
    editorReplica("document-1")!.replaceLocal(PLAN_EDITED);
    applyFilesBufferDraft("project-1", key, PLAN_EDITED);

    const { appStore } = statefulStore();
    const [run] = createSignal<WorkflowRun>(host.run);
    const errors: unknown[] = [];
    let state!: ChatBlueprintState;

    render(() => {
      state = createChatBlueprintState({
        appStore,
        projects: SYNTHETIC_PROJECTS,
        sessionId: () => "sess-1",
        projectDir: () => "/synthetic/repo",
        catalogRun: run,
        catalog: () => PLAN_CATALOG,
        workflowsOpen: () => false,
        setWorkflowsOpen: () => {},
        withWorkflow: (fn) => void fn().catch((err) => errors.push(err)),
        clientOrThrow: () => client,
        onOpenFiles: () => {},
        exitWorkflow: () => {},
      });
      return (
        <BlueprintReviewModal
          reviewOpen={state.reviewOpen()}
          initialView="code"
          selectedBlueprintPath={state.selectedBlueprintPath()}
          blueprintName="Plan A"
          projectId="project-1"
          appStore={appStore}
          roots={SYNTHETIC_PROJECTS[0]!.roots}
          error={state.error()}
          warning={state.warning()}
          tasks={state.reviewTasks()}
          tasksError={state.reviewTasksError()}
          tasksLoading={state.reviewTasksLoading()}
          tasksStale={state.reviewTasksStale()}
          tasksStaleMessage={state.reviewTasksStaleMessage()}
          awaitingApproval={state.awaitingApproval()}
          canApprove={state.reviewCanApprove()}
          changed={state.blueprintChangedWarning()}
          choiceTransitions={[]}
          onClose={() => state.closeReview()}
          onOpenInFiles={() => state.openInFiles()}
          onDocumentSessionChange={state.setDocumentSession}
          onApprove={() => state.approve()}
          onChoiceTransition={() => {}}
          onRequestChanges={() => {}}
        />
      );
    });

    await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_A));
    flush(() => state.openReview({ view: "code" }));
    await waitFor(() => expect(screen.getByTestId("blueprint-review-approve")).toBeTruthy());

    // 1. Dirty draft disables approve with a Save-only message and never saves-and-approves in one click.
    expect((screen.getByTestId("blueprint-review-approve") as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByTestId("blueprint-tasks-loading").textContent).toBe(
      "Tasks do not match your unsaved edits. Save before approving.",
    );
    state.approve();
    await waitFor(() => expect(errors).toHaveLength(1));
    expect(host.approveCalls).toBe(0);
    expect(projectFilesState("project-1").byKey[key]?.dirty).toBe(true);

    // 2. Failed explicit save preserves dirty content and keeps approval blocked.
    expect(await state.savePendingEdits()).toBe(false);
    expect(state.error()).not.toBeNull();
    expect(projectFilesState("project-1").byKey[key]?.dirty).toBe(true);
    expect(editorReplica("document-1")!.history.state.doc.toString()).toBe(PLAN_EDITED);

    // 3. Conflict after save: host swaps to B, leaving the buffer stale with Reload copy.
    failSave = false;
    swapHostAfterSave = true;
    expect(await state.savePendingEdits()).toBe(true);
    await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_B));
    expect(state.reviewTasksStale()).toBe(true);
    expect(screen.getByTestId("blueprint-tasks-loading").textContent).toBe(
      "Tasks do not match the current blueprint text. Reload before approving.",
    );
    expect((screen.getByTestId("blueprint-review-approve") as HTMLButtonElement).disabled).toBe(true);
    expect(host.approvedContent).toBeNull();
    expect(state.reviewOpen()).toBe(true);

    // 4. Subsequent edit + clean save + matching reload enables approve and approves planEditedAgain.
    const planEditedAgain = `${PLAN_EDITED}\n- Follow-up step\n`;
    editorReplica("document-1")!.replaceLocal(planEditedAgain);
    applyFilesBufferDraft("project-1", key, planEditedAgain);
    expect(projectFilesState("project-1").byKey[key]?.dirty).toBe(true);
    swapHostAfterSave = false;
    expect(await state.savePendingEdits()).toBe(true);
    await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(planEditedAgain));
    expect(state.reviewTasksStale()).toBe(false);
    expect((screen.getByTestId("blueprint-review-approve") as HTMLButtonElement).disabled).toBe(false);

    screen.getByTestId("blueprint-review-approve").click();
    await waitFor(() => expect(host.approvedContent).toBe(planEditedAgain));
    expect(host.approvedDigest).toBe(sha256(planEditedAgain));
    expect(host.run.current_phase).toBe("execute");
  });

  it("verifies scope after async hashing and prevents stale completions from closing a newer review", async () => {
    const host = new SyntheticBlueprintHost();
    const approveGate = deferred<Blueprint>();
    const digestGate = deferred<ArrayBuffer>();
    const realDigest = globalThis.crypto.subtle.digest.bind(globalThis.crypto.subtle);
    let interceptDigest = true;

    vi.spyOn(globalThis.crypto.subtle, "digest").mockImplementation(async (algo, data) => {
      if (interceptDigest) {
        interceptDigest = false;
        return digestGate.promise;
      }
      return realDigest(algo, data);
    });

    const baseClient = host.client();
    const client = stubClient({
      ...baseClient,
      approveBlueprint: vi.fn(async () => approveGate.promise),
    });
    mocks.client = client;

    const { appStore, setCurrentProjectId } = statefulStore("project-1");
    const [run, setRun] = createSignal<WorkflowRun>(host.run);
    const workflows = trackWorkflows();

    const { state, dispose } = createRoot((dispose) => ({
      state: createChatBlueprintState({
        appStore,
        projects: SYNTHETIC_PROJECTS,
        sessionId: () => "sess-1",
        projectDir: () => "/synthetic/repo",
        catalogRun: run,
        catalog: () => PLAN_CATALOG,
        workflowsOpen: () => false,
        setWorkflowsOpen: () => {},
        withWorkflow: workflows.withWorkflow,
        clientOrThrow: () => client,
        onOpenFiles: () => {},
        exitWorkflow: () => {},
      }),
      dispose,
    }));

    try {
      await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_A));
      flush(() => state.openReview());

      // Start approve; while async sha256Hex is pending, switch project.
      state.approve(BLUEPRINT_PATH, { reviewedContent: PLAN_A });
      setCurrentProjectId("project-2");
      digestGate.resolve(new Uint8Array(32).buffer);
      await workflows.settle();

      // Scope changed during async hashing -> must NOT post approval.
      expect(client.approveBlueprint).not.toHaveBeenCalled();

      // Switch back, start a second approve, then open a newer review before response returns.
      flush(() => {
        setCurrentProjectId("project-1");
        setRun(makeRun({ id: "run-1", revision: 1 }));
      });
      await waitFor(() => expect(state.inlineApprovalFor(BLUEPRINT_PATH)).toBe("ready"));
      state.approve(BLUEPRINT_PATH, { reviewedContent: PLAN_A });
      await waitFor(() => expect(client.approveBlueprint).toHaveBeenCalledOnce());

      // Newer review opened while first approve is still in flight.
      flush(() => state.openReview({ view: "code" }));
      approveGate.resolve(host.blueprint());
      await workflows.settle();

      // Stale completion MUST NOT close the newer review.
      expect(state.reviewOpen()).toBe(true);
    } finally {
      dispose();
    }
  });

  it("guards choice transitions across deliberate save revision changes, failed saves, and switched runs", async () => {
    const docHost = new DocumentFixture(PLAN_A, { path: BLUEPRINT_PATH, base_sha256: sha256(PLAN_A) });
    let saveMode: "fail" | "bump-revision" | "switch-run" | "clean" = "fail";
    const fired: Array<{ runId: string; transitionId: string; revision: number }> = [];

    const { appStore } = statefulStore("project-1");
    const [run, setRun] = createSignal<WorkflowRun>(
      makeRun({
        revision: 1,
        ui: {
          current_phase_label: "Waiting for approval",
          human_approval_awaiting: true,
          choice_transitions: [{ id: "critique", label: "Run critique", armed: true }],
        },
      }),
    );

    const client = stubClient({
      listBlueprints: vi.fn(async () => []),
      openEditorDocument: async () => docHost.snapshot(),
      syncEditorDocument: docHost.sync,
      submitEditorDocumentUpdate: docHost.submit,
      leaveEditorDocument: async () => undefined,
      createEditorDocumentSnapshot: async () => docHost.snapshot(),
      saveEditorDocument: vi.fn(async () => {
        if (saveMode === "fail") {
          throw new LycaonApiError("save failed", 500, "internal_error");
        }
        const savedText = docHost.text.toString();
        docHost.wire.base_content = savedText;
        docHost.wire.base_sha256 = sha256(savedText);
        docHost.wire.dirty = false;
        docHost.wire.revision++;
        if (saveMode === "bump-revision") {
          setRun(makeRun({ revision: 2, ui: run().ui }));
        } else if (saveMode === "switch-run") {
          setRun(makeRun({ id: "run-2", revision: 1, ui: run().ui }));
        }
        return docHost.snapshot();
      }),
      fireWorkflowTransition: vi.fn(async (runId: string, transitionId: string, body: { expected_revision: number }) => {
        fired.push({ runId, transitionId, revision: body.expected_revision });
        return run();
      }),
      getActiveWorkflowRun: vi.fn(async () => run()),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [run()] })),
      listWorkflows: vi.fn(async () => PLAN_CATALOG),
    });

    const key = seedOpenBuffer(PLAN_A);
    connectFilesEditorDocuments("project-1", () => client, () => "sess-1");
    await resolveEditorDocument("project-1", projectFilesState("project-1").byKey[key]!);

    const errors: unknown[] = [];
    const workflows = trackWorkflows(errors);
    const { state, dispose } = createRoot((dispose) => ({
      state: createChatBlueprintState({
        appStore,
        projects: SYNTHETIC_PROJECTS,
        sessionId: () => "sess-1",
        projectDir: () => "/synthetic/repo",
        catalogRun: run,
        catalog: () => PLAN_CATALOG,
        workflowsOpen: () => false,
        setWorkflowsOpen: () => {},
        withWorkflow: workflows.withWorkflow,
        clientOrThrow: () => client,
        onOpenFiles: () => {},
        exitWorkflow: () => {},
      }),
      dispose,
    }));

    try {
      flush(() => state.openReview());

      // 1. Failed save: must not fire choice transition.
      editorReplica("document-1")!.replaceLocal(PLAN_EDITED);
      applyFilesBufferDraft("project-1", key, PLAN_EDITED);
      state.fireChoiceTransition("critique");
      await workflows.settle();
      expect(state.error()).not.toBeNull();
      expect(fired).toEqual([]);

      // 2. Deliberate save bumps run revision: old choice intent must NOT carry into revision 2.
      saveMode = "bump-revision";
      state.fireChoiceTransition("critique");
      await workflows.settle();
      expect(errors).toHaveLength(1);
      expect(fired).toEqual([]);
      expect(state.reviewOpen()).toBe(true);

      // 3. Switched run during save: must not fire against run-2.
      editorReplica("document-1")!.replaceLocal(PLAN_A);
      applyFilesBufferDraft("project-1", key, PLAN_A);
      saveMode = "switch-run";
      state.fireChoiceTransition("critique");
      await workflows.settle();
      expect(run().id).toBe("run-2");
      expect(fired).toEqual([]);

      // 4. Explicit retry on run-2 succeeds with run-2's current revision.
      saveMode = "clean";
      state.fireChoiceTransition("critique");
      await workflows.settle();
      expect(fired).toEqual([{ runId: "run-2", transitionId: "critique", revision: 1 }]);
    } finally {
      dispose();
    }
  });

  it("ignores out-of-order blueprint fetches and distinguishes non-stale-review 409 errors", async () => {
    const firstFetch = deferred<Blueprint>();
    const secondFetch = deferred<Blueprint>();
    let fetchCount = 0;

    const { appStore, setWorkflowState } = statefulStore("project-1");
    const [run, setRun] = createSignal<WorkflowRun>(
      makeRun({
        ui: {
          current_phase_label: "Waiting for approval",
          human_approval_awaiting: true,
          plan_revision_at: "r1",
        },
      }),
    );
    const errors: unknown[] = [];

    const client = stubClient({
      listBlueprints: vi.fn(async () => [
        {
          id: "bp-1",
          path: BLUEPRINT_PATH,
          title: "Plan",
          status: "draft" as const,
          version: 1,
          updated_at: "2026-12-28T00:00:00Z",
        },
      ]),
      getBlueprint: vi.fn(async () => {
        fetchCount++;
        return fetchCount === 1 ? firstFetch.promise : secondFetch.promise;
      }),
      approveBlueprint: vi.fn(async () => {
        throw new LycaonApiError("not draft", 409, "blueprint_not_draft");
      }),
      getActiveWorkflowRun: vi.fn(async () => run()),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [run()] })),
      listWorkflows: vi.fn(async () => PLAN_CATALOG),
    });
    mocks.client = client;

    const { state, dispose } = createRoot((dispose) => ({
      state: createChatBlueprintState({
        appStore,
        projects: SYNTHETIC_PROJECTS,
        sessionId: () => "sess-1",
        projectDir: () => "/synthetic/repo",
        catalogRun: run,
        catalog: () => PLAN_CATALOG,
        workflowsOpen: () => false,
        setWorkflowsOpen: () => {},
        withWorkflow: (fn) => void fn().catch((err) => errors.push(err)),
        clientOrThrow: () => client,
        onOpenFiles: () => {},
        exitWorkflow: () => {},
      }),
      dispose,
    }));

    try {
      await waitFor(() => expect(fetchCount).toBe(1));
      setRun(
        makeRun({
          ui: {
            current_phase_label: "Waiting for approval",
            human_approval_awaiting: true,
            plan_revision_at: "r2",
          },
        }),
      );
      await waitFor(() => expect(fetchCount).toBe(2));

      // Newer fetch resolves first, then older fetch resolves later -> newer content MUST win.
      secondFetch.resolve({
        id: "bp-1",
        project_id: "project-1",
        path: BLUEPRINT_PATH,
        title: "Plan B",
        content: PLAN_B,
        display_content: PLAN_B,
        tasks: [{ id: "plan-1", title: "Worker leg", files: ["**/*"], default: true }],
        status: "draft",
        version: 1,
        updated_at: "2026-12-28T00:00:00Z",
      } as Blueprint);
      await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_B));

      firstFetch.resolve({
        id: "bp-1",
        project_id: "project-1",
        path: BLUEPRINT_PATH,
        title: "Plan A",
        content: PLAN_A,
        display_content: PLAN_A,
        tasks: [{ id: "plan-1", title: "Worker leg", files: ["**/*"], default: true }],
        status: "draft",
        version: 1,
        updated_at: "2026-12-28T00:00:00Z",
      } as Blueprint);
      await Promise.resolve();
      await Promise.resolve();
      expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_B);

      // Unrelated 409 (blueprint_not_draft) must NOT trigger workflow refresh and rethrows original error.
      flush(() => state.openReview());
      state.approve(BLUEPRINT_PATH, { reviewedContent: PLAN_B });
      await waitFor(() => expect(errors).toHaveLength(1));
      expect(errors[0]).toBeInstanceOf(LycaonApiError);
      expect(setWorkflowState).not.toHaveBeenCalled();
      expect(state.reviewOpen()).toBe(true);
    } finally {
      dispose();
    }
  });

  it("never overrides transcript reviewedContent A with dirty Files B, and refuses newer C arriving after save before continuation", async () => {
    const planC = `${PLAN_B}\n## Unreviewed C\n`;
    const host = new SyntheticBlueprintHost();
    const docHost = new DocumentFixture(PLAN_A, { path: BLUEPRINT_PATH, base_sha256: sha256(PLAN_A) });
    const savedBodies: string[] = [];
    let replaceWithCAfterSave = false;

    const baseClient = host.client();
    const client = stubClient({
      ...baseClient,
      openEditorDocument: async () => docHost.snapshot(),
      syncEditorDocument: docHost.sync,
      submitEditorDocumentUpdate: docHost.submit,
      leaveEditorDocument: async () => undefined,
      createEditorDocumentSnapshot: async () => docHost.snapshot(),
      saveEditorDocument: vi.fn(async () => {
        const savedText = docHost.text.toString();
        savedBodies.push(savedText);
        docHost.wire.base_content = savedText;
        docHost.wire.base_sha256 = sha256(savedText);
        docHost.wire.dirty = false;
        docHost.wire.revision++;
        host.content = savedText;
        const snap = docHost.snapshot();
        if (replaceWithCAfterSave) {
          // Newer unreviewed content C replaces the base right after save before approve continues.
          queueMicrotask(() => {
            editorReplica("document-1")!.replaceLocal(planC);
            const replica = editorReplica("document-1")!;
            Object.defineProperty(replica, "baseText", { configurable: true, get: () => planC });
          });
        }
        return snap;
      }),
    });
    mocks.client = client;

    const key = seedOpenBuffer(PLAN_A);
    connectFilesEditorDocuments("project-1", () => client, () => "sess-1");
    await resolveEditorDocument("project-1", projectFilesState("project-1").byKey[key]!);
    editorReplica("document-1")!.replaceLocal(PLAN_B);
    applyFilesBufferDraft("project-1", key, PLAN_B);

    const { appStore } = statefulStore("project-1");
    const [run] = createSignal<WorkflowRun>(host.run);
    const errors: unknown[] = [];
    let state!: ChatBlueprintState;

    render(() => {
      state = createChatBlueprintState({
        appStore,
        projects: SYNTHETIC_PROJECTS,
        sessionId: () => "sess-1",
        projectDir: () => "/synthetic/repo",
        catalogRun: run,
        catalog: () => PLAN_CATALOG,
        workflowsOpen: () => false,
        setWorkflowsOpen: () => {},
        withWorkflow: (fn) => void fn().catch((err) => errors.push(err)),
        clientOrThrow: () => client,
        onOpenFiles: () => {},
        exitWorkflow: () => {},
      });
      return (
        <BlueprintCard
          anchorId="card-dirty-isolation"
          view={blueprintCardViewFromMeta(makeMeta())}
          blueprintName="Plan A"
          content={PLAN_A}
          tasks={state.blueprintTasksFor(BLUEPRINT_PATH)}
          tasksError={state.blueprintTasksErrorFor(BLUEPRINT_PATH)}
          loading={false}
          warning={null}
          onRevise={() => {}}
          onOpen={() => state.openReview({ blueprintPath: BLUEPRINT_PATH })}
          onApprove={() => state.approve(BLUEPRINT_PATH, { reviewedContent: PLAN_A })}
        />
      );
    });

    await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_A));

    // 1. Transcript card shows A while Files buffer has dirty B:
    // clicking Approve on the transcript card MUST approve A only and MUST NOT save or substitute dirty B.
    screen.getByTestId("blueprint-approve").click();
    await waitFor(() => expect(host.approvedContent).toBe(PLAN_A));
    expect(savedBodies).toEqual([]);
    expect(host.submittedDigests).toEqual([sha256(PLAN_A)]);
    expect(projectFilesState("project-1").byKey[key]?.dirty).toBe(true);

    // 2. Modal with dirty Files buffer B refuses approval without saving or substituting dirty B/C.
    host.approvedContent = null;
    host.approvedDigest = null;
    host.submittedDigests = [];
    host.run = makeRun({ revision: 1 });
    replaceWithCAfterSave = true;
    flush(() => state.openReview({ view: "code" }));
    state.approve();
    await waitFor(() => expect(errors).toHaveLength(1));
    expect(savedBodies).toEqual([]);
    expect(host.submittedDigests).toEqual([]);
    expect(host.approvedContent).toBeNull();
    expect(state.reviewOpen()).toBe(true);
  });

  it("prevents switched scope from saving another project buffer and never retries failed modal saves into approval", async () => {
    const saveGate = deferred<boolean>();
    const saveCalls: string[] = [];
    const docHost2 = new DocumentFixture(PLAN_A, {
      id: "document-2",
      path: BLUEPRINT_PATH,
      base_sha256: sha256(PLAN_A),
    });

    const host = new SyntheticBlueprintHost();
    const baseClient = host.client();
    const client = stubClient({
      ...baseClient,
      openEditorDocument: async () => docHost2.snapshot(),
      syncEditorDocument: docHost2.sync,
      submitEditorDocumentUpdate: docHost2.submit,
      leaveEditorDocument: async () => undefined,
      createEditorDocumentSnapshot: async () => docHost2.snapshot(),
      saveEditorDocument: vi.fn(async () => {
        saveCalls.push("saved-other-buffer");
        return docHost2.snapshot();
      }),
    });
    mocks.client = client;

    // Seed a dirty buffer in project-2 so a scope switch during documentSession.save() would hit it if unpinned.
    const key2 = openFilesBuffer("project-2", {
      rootId: "root-2",
      rootLabel: "repo-2",
      path: BLUEPRINT_PATH,
      intent: "permanent",
    });
    applyFilesBufferLoad("project-2", key2, {
      file_id: "",
      version_id: "",
      workspace_id: "workspace-2",
      workspace_kind: "project",
      root_id: "root-2",
      path: BLUEPRINT_PATH,
      content: PLAN_A,
      sha256: sha256(PLAN_A),
      encoding: "utf-8",
      writable: true,
      over_limit: false,
      binary: false,
      size_bytes: PLAN_A.length,
    });
    applyFilesBufferEditorDocument("project-2", key2, {
      encoding: "utf-8",
      fileId: "file-2",
      documentId: "document-2",
      revision: 1,
      diverged: false,
      absent: false,
      heldAgentVersionId: null,
      localGeneration: 1,
      dirty: false,
      baseSha256: sha256(PLAN_A),
      eol: "lf",
      baseEol: "lf",
      mixedEol: false,
      baseMixedEol: false,
      sizeBytes: PLAN_A.length,
    });
    connectFilesEditorDocuments("project-2", () => client, () => "sess-1");
    await resolveEditorDocument("project-2", projectFilesState("project-2").byKey[key2]!);
    editorReplica("document-2")!.replaceLocal(PLAN_EDITED);
    applyFilesBufferDraft("project-2", key2, PLAN_EDITED);

    const { appStore, setCurrentProjectId } = statefulStore("project-1");
    const [run] = createSignal<WorkflowRun>(host.run);
    const workflows = trackWorkflows();
    const saveStarted = deferred<void>();
    const documentSessionSave = vi.fn(() => {
      saveStarted.resolve();
      return saveGate.promise;
    });

    const { state, dispose } = createRoot((dispose) => ({
      state: createChatBlueprintState({
        appStore,
        projects: SYNTHETIC_PROJECTS,
        sessionId: () => "sess-1",
        projectDir: () => "/synthetic/repo",
        catalogRun: run,
        catalog: () => PLAN_CATALOG,
        workflowsOpen: () => false,
        setWorkflowsOpen: () => {},
        withWorkflow: workflows.withWorkflow,
        clientOrThrow: () => client,
        onOpenFiles: () => {},
        exitWorkflow: () => {},
      }),
      dispose,
    }));

    try {
      await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_A));
      state.setDocumentSession({ save: documentSessionSave });
      const savePromise = state.savePendingEdits();

      // Confirm save actually started before switching scope, then fail save (false) and settle.
      await saveStarted.promise;
      expect(documentSessionSave).toHaveBeenCalledOnce();
      setCurrentProjectId("project-2");
      saveGate.resolve(false);
      expect(await savePromise).toBe(false);
      await workflows.settle();

      // Switched scope MUST NOT save project-2's dirty buffer and MUST NOT approve.
      expect(saveCalls).toEqual([]);
      expect(host.approveCalls).toBe(0);
      expect(projectFilesState("project-2").byKey[key2]?.dirty).toBe(true);
    } finally {
      dispose();
    }
  });
});
