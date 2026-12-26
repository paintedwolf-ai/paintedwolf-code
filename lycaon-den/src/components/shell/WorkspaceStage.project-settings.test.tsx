import { fireEvent, render, screen } from "@solidjs/testing-library";
import { flush, type ComponentProps } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ApprovalConfigResponse, ModelPolicy, Session, VerifySettingsResponse } from "../../api/types.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createSettingsStore } from "../../store/settings-store.ts";
import type { ProjectContextSection } from "../../settings/settings-nav-model.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { projectConfigSurfaceKey } from "../../ui/resident-surfaces.ts";
import { WorkspaceStage } from "./WorkspaceStage.tsx";

const PAGE_PROJECT = "project-a";
const OTHER_PROJECT = "project-b";

const connection = vi.hoisted(() => ({ client: null as unknown }));
vi.mock("../../platform/connection/app-connection.ts", () => ({
  connectAppBackend: vi.fn(),
  getLycaonClient: () => connection.client,
}));

const policy: ModelPolicy = {
  coordinator: { provider_id: "local", model: "one" },
  agent_pool: { selection: "round_robin", models: [] },
};
const approvals: ApprovalConfigResponse = {
  scope: "project", rules: [], managed_rules: [], merged_from: [],
  approval_posture: "balanced", ai_rationale_enabled: true, never_ask: false,
  field_sources: { approval_posture: "override", ai_rationale_enabled: "override", never_ask: "default" },
  defaults: { approval_posture: "balanced", ai_rationale_enabled: true, never_ask: false },
};
const verify: VerifySettingsResponse = {
  scope: "project", test: "make test", verify_path: "verify.yaml", backend_configured: true,
};

/** Every section that saves for its project, with the edit a person makes there. */
const EDITS = {
  "edit-review": {
    write: "updateReviewSettings",
    edit: () => fireEvent.input(screen.getByTestId("edit-review-path-0"), { target: { value: "src/a/**" } }),
  },
  approvals: {
    write: "updateApprovalsSettings",
    edit: () => {
      flush(() => fireEvent.click(screen.getByTestId("approvals-tab-ask")));
      fireEvent.click(screen.getByTestId("approval-ai-rationale-toggle"));
    },
  },
  providers: {
    write: "updateModelPolicySettings",
    edit: () => fireEvent.click(screen.getByTestId("project-override-toggle")),
  },
  tests: {
    write: "updateVerifySettings",
    edit: () => {
      flush(() => fireEvent.input(screen.getByTestId("verify-editor-command"), { target: { value: "make check" } }));
      fireEvent.click(screen.getByTestId("verify-editor-save"));
    },
  },
} as const satisfies Partial<Record<ProjectContextSection, { write: string; edit: () => void }>>;

type EditedSection = keyof typeof EDITS;
const STEPS = ["open", "edit", "delay", "answer"] as const;

function mountPage(section: EditedSection) {
  const answers: (() => void)[] = [];
  const held = <T,>(value: T) => vi.fn(() => new Promise<T>((resolve) => { answers.push(() => resolve(value)); }));
  const review = { scope: "project" as const, review_paths: [{ path: "src/**", tool: "" }], merged_from: [] };
  const client = stubClient({
    getReviewSettings: vi.fn(async () => review), updateReviewSettings: held(review),
    getApprovalsSettings: vi.fn(async () => approvals), updateApprovalsSettings: held(approvals),
    listApprovalGrants: vi.fn(async () => ({ grants: [] })),
    listProviders: vi.fn(async () => ({ providers: [] })), listModelRuleWarnings: vi.fn(async () => []),
    getModelPolicySettings: vi.fn(async () => policy), updateModelPolicySettings: held(policy),
    getVerifySettings: vi.fn(async () => verify), updateVerifySettings: held(verify),
  });
  connection.client = client;
  const appStore = createAppStore();
  appStore.actions.setSidecarStatus("connected");
  const show = (projectId: string) => flush(() => appStore.actions.setCurrentSession({
    id: `chat-${projectId}`, project_id: projectId, workspace_path: `/${projectId}`,
  } as Session));
  show(PAGE_PROJECT);
  const props = {
    surfaceKey: projectConfigSurfaceKey(PAGE_PROJECT), appStore, settingsStore: createSettingsStore(),
    projects: mockProjectsStore([wireProject(`/${PAGE_PROJECT}`, PAGE_PROJECT), wireProject(`/${OTHER_PROJECT}`, OTHER_PROJECT)]),
    activeChat: () => undefined, searchArgs: () => undefined,
    navigation: { contextSection: () => section, closeSettingsNav: vi.fn() },
    sessionNavigation: {}, projectLifecycle: {}, peerWindows: {}, workspaceContext: { backFor: () => null },
  } as unknown as ComponentProps<typeof WorkspaceStage>;
  render(() => <WorkspaceStage {...props} />);
  return { client, show, answer: () => { for (const settle of answers.splice(0)) settle(); } };
}

describe("a project's settings page", () => {
  beforeEach(() => { vi.useFakeTimers(); });
  afterEach(() => { vi.useRealTimers(); });

  const cases = (Object.keys(EDITS) as EditedSection[]).flatMap((section) =>
    STEPS.map((before) => ({ section, before })));

  it.each(cases)("reads and writes $section only for its own project when another comes forward before: $before", async ({ section, before }) => {
    const page = mountPage(section);
    const run = {
      open: () => vi.advanceTimersByTimeAsync(0),
      edit: async () => { EDITS[section].edit(); flush(); },
      delay: () => vi.advanceTimersByTimeAsync(1_000),
      answer: async () => { page.answer(); await vi.advanceTimersByTimeAsync(1_000); },
    };
    for (const step of STEPS) {
      if (step === before) page.show(OTHER_PROJECT);
      await run[step]();
    }

    const calls = Object.entries(page.client).flatMap(([method, fn]) =>
      (fn as unknown as { mock: { calls: unknown[][] } }).mock.calls.map((args) => ({ method, args })));
    const writes = calls.filter(({ method }) => method === EDITS[section].write);
    expect(writes.length).toBeGreaterThan(0);
    for (const { args } of writes) expect(args).toContain(PAGE_PROJECT);
    expect(calls.filter(({ args }) => args.includes(OTHER_PROJECT))).toEqual([]);
  });
});
