import "../../test/document-outbox-fixture.ts";
import { createHash } from "node:crypto";
import { createSignal } from "solid-js";
import { cleanup, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import { TranscriptItemRow } from "./TranscriptItemRow.tsx";
import {
  createChatBlueprintState,
  type ChatBlueprintState,
} from "../blueprint/chat-blueprint-state.ts";
import { blueprintCardViewFromMeta } from "../../blueprint/blueprint-card-view.ts";
import { resetBlueprintWorkspaceOffersForTests } from "../../blueprint/blueprint-workspace-modal.ts";
import { stubClient } from "../../test/client-fixture.ts";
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
import type { DisplayTranscriptItem } from "../../chat/transcript/projection/transcript-item-model.ts";

const mocks = vi.hoisted(() => ({
  client: null as LycaonClient | null,
}));

vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => mocks.client,
}));

const BLUEPRINT_PATH = overlayRel("blueprints", "plan-1.md");
const PLAN_A =
  "---\nid: 11111111-1111-4111-8111-111111111111\nstatus: draft\ntitle: Plan A\n---\n\n## Goal\n\nShip feature A safely.\n\n## Approach\n\nStep A.\n";
const PLAN_B =
  "---\nid: 11111111-1111-4111-8111-111111111111\nstatus: draft\ntitle: Plan B\n---\n\n## Goal\n\nShip revised plan B.\n\n## Approach\n\nStep B.\n";

const PLAN_CATALOG: readonly WorkflowSummary[] = [
  { id: "plan", version: "1.0.0", name: "Plan", supports_blueprints: true },
];

const SYNTHETIC_PROJECTS: readonly Project[] = [
  {
    id: "project-1",
    roots: [{ id: "root-1", path: "/synthetic/repo", label: "repo", is_primary: true }],
  },
] as Project[];

function sha256(text: string): string {
  return createHash("sha256").update(text).digest("hex");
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

function makeBlueprintRowItem(content: string): DisplayTranscriptItem {
  const meta = makeMeta();
  return {
    kind: "blueprint_card",
    key: "m-blueprint-1",
    meta,
    content,
    view: blueprintCardViewFromMeta(meta),
  };
}

function makeStore(): AppStore {
  const [workflowRuns, setWorkflowRuns] = createSignal<WorkflowRun[]>([]);
  const [activeWorkflowRun, setActiveWorkflowRun] = createSignal<WorkflowRun | null>(null);
  return {
    state: {
      messages: [],
      sessionViewEpoch: 1,
      workflowEventEpoch: 1,
      workflowCatalog: PLAN_CATALOG,
      blueprints: [],
      get currentSession() {
        return { id: "sess-1", project_id: "project-1" };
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
      setWorkflowState: vi.fn(
        (
          _sessionId: string,
          _epoch: number,
          snapshot: { activeWorkflowRun?: WorkflowRun; workflowRuns: WorkflowRun[] },
        ) => {
          setActiveWorkflowRun(snapshot.activeWorkflowRun ?? null);
          setWorkflowRuns(snapshot.workflowRuns);
        },
      ),
      setWorkflowCatalog: vi.fn(),
    },
  } as unknown as AppStore;
}

class SyntheticBlueprintHost {
  blueprintId = "11111111-1111-4111-8111-111111111111";
  content = PLAN_A;
  title = "Plan A";
  run: WorkflowRun = makeRun();
  approvedDigest: string | null = null;
  approvedContent: string | null = null;
  submittedDigests: string[] = [];
  approveCalls = 0;
  pendingGet: ReturnType<typeof deferred<Blueprint>> | null = null;

  blueprint(): Blueprint {
    return {
      id: this.blueprintId,
      project_id: "project-1",
      path: BLUEPRINT_PATH,
      title: this.title,
      content: this.content,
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
        if (this.pendingGet) {
          const gate = this.pendingGet;
          this.pendingGet = null;
          return gate.promise;
        }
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
          if (!body.content_digest.trim() || sha256(this.content) !== body.content_digest.trim()) {
            throw new LycaonApiError("blueprint changed; reload it", 409, "blueprint_content_conflict");
          }
          if (body.workflow_run_id !== this.run.id) {
            throw new LycaonApiError("no active workflow run", 409, "workflow_run_not_active");
          }
          if (body.expected_revision !== this.run.revision) {
            throw new LycaonApiError("workflow run changed; reload it", 409, "workflow_revision_conflict");
          }
          this.approvedDigest = body.content_digest;
          this.approvedContent = this.content;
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

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  mocks.client = null;
  resetBlueprintWorkspaceOffersForTests();
});

describe("TranscriptItemRow blueprint reactivity", () => {
  it("renders loaded blueprint content and sends it as reviewedContent when content loads after the row mounts", async () => {
    const host = new SyntheticBlueprintHost();
    const initialLoad = deferred<Blueprint>();
    host.pendingGet = initialLoad;
    const client = host.client();
    mocks.client = client;

    const appStore = makeStore();
    const [run] = createSignal<WorkflowRun>(host.run);
    const errors: unknown[] = [];
    const approveCalls: Array<{
      blueprintPath?: string;
      options?: { reviewedContent?: string | null };
    }> = [];
    const rowItem = makeBlueprintRowItem("");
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
      const trackedBlueprint: ChatBlueprintState = {
        ...state,
        approve: (blueprintPath, options) => {
          approveCalls.push({ blueprintPath, options });
          state.approve(blueprintPath, options);
        },
      };
      return (
        <TranscriptItemRow
          item={() => rowItem}
          messages={[]}
          messageById={() => new Map()}
          reviewTurns={() => new Map()}
          visibleTurnActive={false}
          sessionId="sess-1"
          projectId="project-1"
          blueprint={trackedBlueprint}
        />
      );
    });

    // Row is mounted before blueprint content finishes loading.
    expect(screen.getByTestId("blueprint-card")).toBeTruthy();
    expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBeNull();
    expect(screen.queryByTestId("blueprint-card-body")?.textContent ?? "").not.toContain(
      "Ship feature A safely.",
    );

    // Load the blueprint after the row is already drawn.
    initialLoad.resolve(host.blueprint());
    await waitFor(() =>
      expect(screen.getByTestId("blueprint-card-body").textContent).toContain(
        "Ship feature A safely.",
      ),
    );

    // Approve from the real row and verify reviewedContent matches the loaded text.
    screen.getByTestId("blueprint-approve").click();
    await waitFor(() => expect(host.approvedContent).toBe(PLAN_A));
    expect(errors).toEqual([]);
    expect(approveCalls).toEqual([
      { blueprintPath: BLUEPRINT_PATH, options: { reviewedContent: PLAN_A } },
    ]);
    expect(host.approvedDigest).toBe(sha256(PLAN_A));
  });

  it("updates visible text and reviewedContent from A to B after an approval conflict reloads B", async () => {
    const host = new SyntheticBlueprintHost();
    const client = host.client();
    mocks.client = client;

    const appStore = makeStore();
    const [run] = createSignal<WorkflowRun>(host.run);
    const errors: unknown[] = [];
    const approveCalls: Array<{
      blueprintPath?: string;
      options?: { reviewedContent?: string | null };
    }> = [];
    const rowItem = makeBlueprintRowItem(PLAN_A);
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
      const trackedBlueprint: ChatBlueprintState = {
        ...state,
        approve: (blueprintPath, options) => {
          approveCalls.push({ blueprintPath, options });
          state.approve(blueprintPath, options);
        },
      };
      return (
        <TranscriptItemRow
          item={() => rowItem}
          messages={[]}
          messageById={() => new Map()}
          reviewTurns={() => new Map()}
          visibleTurnActive={false}
          sessionId="sess-1"
          projectId="project-1"
          blueprint={trackedBlueprint}
        />
      );
    });

    await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_A));
    expect(screen.getByTestId("blueprint-card-body").textContent).toContain(
      "Ship feature A safely.",
    );

    // Host advances to B before the first approval click.
    host.content = PLAN_B;
    host.title = "Plan B";

    screen.getByTestId("blueprint-approve").click();
    await waitFor(() => expect(errors).toHaveLength(1));
    expect(host.approvedContent).toBeNull();
    expect(host.submittedDigests).toEqual([sha256(PLAN_A)]);
    expect(approveCalls).toEqual([
      { blueprintPath: BLUEPRINT_PATH, options: { reviewedContent: PLAN_A } },
    ]);

    // Conflict reload brings B into blueprint state; the row must display B.
    await waitFor(() => expect(state.blueprintContentFor(BLUEPRINT_PATH)).toBe(PLAN_B));
    await waitFor(() =>
      expect(screen.getByTestId("blueprint-card-body").textContent).toContain(
        "Ship revised plan B.",
      ),
    );

    // Approving again from the same row sends B as reviewedContent and succeeds.
    screen.getByTestId("blueprint-approve").click();
    await waitFor(() => expect(host.approvedContent).toBe(PLAN_B));
    expect(approveCalls).toEqual([
      { blueprintPath: BLUEPRINT_PATH, options: { reviewedContent: PLAN_A } },
      { blueprintPath: BLUEPRINT_PATH, options: { reviewedContent: PLAN_B } },
    ]);
    expect(host.approvedDigest).toBe(sha256(PLAN_B));
    expect(host.submittedDigests).toEqual([sha256(PLAN_A), sha256(PLAN_B)]);
  });
});
