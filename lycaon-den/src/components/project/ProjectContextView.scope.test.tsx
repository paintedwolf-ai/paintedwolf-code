// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import type { ComponentProps } from "@solidjs/web";
import { WorkspaceStage } from "../shell/WorkspaceStage.tsx";
import { installShellNavigationSinks } from "../shell/shell-navigation-sinks.ts";
import { openSourceLocation, resetOpenSourceForTests } from "../../platform/navigation/open-source.ts";
import { SettingsSectionSurface } from "../settings/SettingsSectionSurface.tsx";
import { EditReviewSettingsPanel } from "../settings/appearance/EditReviewSettingsPanel.tsx";
import { loadSettingsPanel } from "../../settings/settings-actions.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { createSettingsStore, INITIAL_SETTINGS_STATE } from "../../store/settings-store.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { providerModel } from "../../test/provider-fixtures.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import type {
  ModelPolicy,
  ModelPolicyPatch,
  ProviderMeta,
  ReviewSettingsResponse,
  Session,
  UpdateReviewSettingsRequest,
} from "../../api/types.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { ProjectContextSection } from "../../settings/settings-nav-model.ts";

const clientRef = vi.hoisted(() => ({ current: null as LycaonClient | null }));

vi.mock("../../platform/connection/app-connection.ts", () => ({
  connectAppBackend: vi.fn(),
  getLycaonClient: () => clientRef.current,
}));

vi.mock("../../platform/windows/item-windows.ts", async (original) => ({
  ...(await original<typeof import("../../platform/windows/item-windows.ts")>()),
  startItemWindowViewMirror: vi.fn(() => new Promise(() => {})),
}));

vi.mock("../../platform/windows/workspace-view-registry.ts", async (original) => ({
  ...(await original<typeof import("../../platform/windows/workspace-view-registry.ts")>()),
  startWorkspaceViewPresentationMirror: vi.fn(() => new Promise(() => {})),
}));

const catalog: ProviderMeta[] = [
  {
    id: "openai",
    kind: "openai",
    label: "OpenAI",
    base_url: "https://api.openai.com/v1",
    configured: true,
    ready_to_assign: true,
    credential_present: true,
    credential_source: "stored",
    requires_api_key: true,
    features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
    models: [providerModel("gpt-4o"), providerModel("gpt-4o-mini")],
  },
  {
    id: "ollama",
    kind: "ollama",
    label: "Ollama",
    base_url: "http://localhost:11434/v1",
    configured: true,
    ready_to_assign: true,
    credential_present: false,
    credential_source: "none",
    requires_api_key: false,
    features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
    models: [providerModel("llama3.1")],
  },
];

function makeSession(id: string, projectId: string, workspacePath: string): Session {
  return {
    id,
    root_session_id: id,
    project_id: projectId,
    workspace_path: workspacePath,
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    posture: "build",
    mode: "agent",
    started: true,
    status: "idle",
    created_at: "t",
    activity_at: "t",
    updated_at: "t",
  };
}

function makeHarness() {
  const projA = wireProject("/tmp/proj-a", "proj-a");
  const projB = wireProject("/tmp/proj-b", "proj-b");
  const projects = mockProjectsStore([projA, projB]);
  const appStore = createAppStore();
  appStore.actions.setSidecarStatus("connected");
  const shell = createShellStore("connected");

  // Both projects leave the lite model to the device, so their stored and effective policies differ.
  const storedPolicies: Record<string, ModelPolicy> = {
    global: {
      coordinator: { provider_id: "openai", model: "gpt-4o" },
      lite: { provider_id: "openai", model: "gpt-4o-mini" },
      agent_pool: { selection: "round_robin", models: [] },
    },
    "proj-a": {
      coordinator: { provider_id: "openai", model: "gpt-4o-mini" },
      agent_pool: { selection: "round_robin", models: [{ provider_id: "openai", model: "gpt-4o-mini" }] },
    },
    "proj-b": {
      coordinator: { provider_id: "ollama", model: "llama3.1" },
      agent_pool: { selection: "round_robin", models: [{ provider_id: "ollama", model: "llama3.1" }] },
    },
  };

  const storedReviews: Record<string, ReviewSettingsResponse> = {
    global: {
      scope: "global",
      review_paths: [{ path: "global-only/**", tool: "" }],
      owned_review_paths: [{ path: "global-only/**", tool: "" }],
      inherited_review_paths: [],
      skips: [],
      merged_from: [],
    },
    "proj-a": {
      scope: "project",
      review_paths: [{ path: "a-only/**", tool: "" }],
      owned_review_paths: [{ path: "a-only/**", tool: "" }],
      inherited_review_paths: [],
      skips: [],
      merged_from: [],
    },
    "proj-b": {
      scope: "project",
      review_paths: [{ path: "b-only/**", tool: "" }],
      owned_review_paths: [{ path: "b-only/**", tool: "" }],
      inherited_review_paths: [],
      skips: [],
      merged_from: [],
    },
  };

  const policyGetTargets: Array<string | undefined> = [];
  const policyPatchTargets: Array<{ projectId: string | undefined; patch: ModelPolicyPatch }> = [];
  const reviewGetTargets: Array<string | undefined> = [];
  const reviewPatchTargets: Array<{ projectId: string | undefined; update: UpdateReviewSettingsRequest }> = [];

  const client = stubClient({
    listProviders: vi.fn(async () => ({ providers: catalog })),
    listModelRuleWarnings: vi.fn(async () => []),
    getModelPolicySettings: vi.fn(async (projectId?: string, effective?: boolean) => {
      policyGetTargets.push(projectId);
      const stored = storedPolicies[projectId ?? "global"]!;
      return structuredClone(effective ? { ...storedPolicies.global, ...stored } : stored);
    }),
    updateModelPolicySettings: vi.fn(async (patch: ModelPolicyPatch, projectId?: string) => {
      policyPatchTargets.push({ projectId, patch });
      const key = projectId ?? "global";
      const current = storedPolicies[key]!;
      const next: ModelPolicy = {
        ...current,
        coordinator: patch.coordinator === undefined ? current.coordinator : patch.coordinator ?? undefined,
        lite: patch.lite === undefined ? current.lite : patch.lite ?? undefined,
        agent_pool: patch.agent_pool ?? current.agent_pool,
      };
      storedPolicies[key] = next;
      return structuredClone(next);
    }),
    getReviewSettings: vi.fn(async (projectId?: string) => {
      reviewGetTargets.push(projectId);
      const key = projectId ?? "global";
      return structuredClone(storedReviews[key]!);
    }),
    updateReviewSettings: vi.fn(async (update: UpdateReviewSettingsRequest, projectId?: string) => {
      reviewPatchTargets.push({ projectId, update });
      const key = projectId ?? "global";
      const current = storedReviews[key]!;
      const next: ReviewSettingsResponse = {
        ...current,
        review_paths: update.review_paths ?? current.review_paths,
      };
      storedReviews[key] = next;
      return structuredClone(next);
    }),
  });
  clientRef.current = client;

  return {
    projA,
    projB,
    projects,
    appStore,
    shell,
    storedPolicies,
    storedReviews,
    policyGetTargets,
    policyPatchTargets,
    reviewGetTargets,
    reviewPatchTargets,
    client,
  };
}

function registerSinks(h: ReturnType<typeof makeHarness>, openedStages: string[]) {
  render(() => {
    installShellNavigationSinks({
      shell: h.shell,
      appStore: h.appStore,
      projects: h.projects,
      activeChat: () =>
        h.appStore.state.currentSession
          ? { projectId: h.appStore.state.currentSession.project_id, sessionId: h.appStore.state.currentSession.id }
          : null,
      openStageWithPlacement: (stage) => {
        openedStages.push(stage);
      },
      openSearch: vi.fn(),
      closeSearch: vi.fn(),
      closeCrossbar: vi.fn(),
      revealConversation: vi.fn(async () => true),
      resumeSession: vi.fn(async () => undefined),
      openNotificationSession: vi.fn(),
      revealWorkerAnchor: vi.fn(async () => true),
      setNav: vi.fn(),
      openSettings: vi.fn(),
      selectContextSection: vi.fn(),
      showNoProviderBanner: () => false,
    });
    return null;
  });
}

function mountProjectConfigStage(
  h: ReturnType<typeof makeHarness>,
  projectId: string,
  section: ProjectContextSection,
  settingsProjectDir: () => string | undefined = () => "/tmp/proj-a",
) {
  const settingsStore = createSettingsStore({ ...INITIAL_SETTINGS_STATE });
  const callbacks = {
    navigateFromSearch: vi.fn(async () => true),
    startEmptySession: vi.fn(async () => true),
    openSettings: vi.fn(),
    openStageWithPlacement: vi.fn(),
    openSearch: vi.fn(),
    openMoveDialog: vi.fn(),
    setFoldersPanelProjectId: vi.fn(),
    toggleStar: vi.fn(async () => undefined),
    renameProject: vi.fn(async () => undefined),
    openProject: vi.fn(),
    showConversation: vi.fn(async () => true),
    startOpenFolder: vi.fn(async () => undefined),
    openCloneDialog: vi.fn(),
    deleteProject: vi.fn(async () => undefined),
    setHomeSection: vi.fn(),
    selectContextSection: vi.fn(),
    selectSettingsSection: vi.fn(),
    openFileInNewWindow: vi.fn(),
    openFileWindow: vi.fn(),
    detachStageToWindow: vi.fn(async () => undefined),
    revealInTranscript: vi.fn(),
    focusComposer: vi.fn(),
  };
  const props = {
    shell: h.shell,
    surfaceKey: `project-config:${projectId}`,
    appStore: h.appStore,
    projects: h.projects,
    recents: {},
    activeChat: () =>
      h.appStore.state.currentSession
        ? { projectId: h.appStore.state.currentSession.project_id, sessionId: h.appStore.state.currentSession.id }
        : null,
    attention: { state: { rows: [] } },
    homeSection: () => "recents",
    homeSummaries: () => [],
    attentionIndex: () => new Map(),
    providerGap: () => undefined,
    settingsStore,
    costStore: {},
    navigation: {
      settingsSection: () => "general",
      generalInitialTab: () => undefined,
      advancedInitialTab: () => undefined,
      contextSection: () => section,
      closeSettingsNav: vi.fn(),
      openContextSection: vi.fn(),
      ...callbacks,
    },
    sessionNavigation: { sessionRetirementDeps: () => ({ client: h.client }), ...callbacks },
    projectLifecycle: callbacks,
    peerWindows: { beginFileWindowDrag: vi.fn(), transferFileTab: vi.fn(async () => "token"), ...callbacks },
    workspaceContext: { backFor: vi.fn(() => null), stageBack: vi.fn(() => null) },
    settingsProjectDir,
    setSecurityScannersFeature: vi.fn(),
    openProjectTrustSettings: vi.fn(),
    openExtensionsSettings: vi.fn(),
    searchArgs: () => ({ originProjectId: projectId, seed: "", serial: 1 }),
    homeLaunch: { submit: vi.fn(() => "launch-1"), restoredComposition: () => undefined },
    ...callbacks,
  } as unknown as ComponentProps<typeof WorkspaceStage>;

  return { ...render(() => <WorkspaceStage {...props} />), settingsStore };
}

/** The pickers start from what the project itself stores, not from what it inherits. */
function expectStoredModels(view: ReturnType<typeof mountProjectConfigStage>, coordinator: string) {
  const picked = (id: string) => view.getByTestId(id).dataset.value;
  expect(picked("coordinator-model-picker")).toContain(coordinator);
  expect(picked("lite-model-picker")).toBe("");
}

describe("project-config settings scope resolution", () => {
  beforeEach(() => {
    localStorage.clear();
    resetOpenSourceForTests();
  });

  afterEach(() => {
    vi.useRealTimers();
    resetOpenSourceForTests();
  });

  it("targets project B for Models load and write after cross-project open-source from session A", async () => {
    const h = makeHarness();
    h.appStore.actions.setCurrentSession(makeSession("sess-a", "proj-a", "/tmp/proj-a"));
    h.shell.commitStageScope({ projectId: "proj-a", sessionId: "sess-a" });

    const openedStages: string[] = [];
    registerSinks(h, openedStages);

    await openSourceLocation({
      projectId: "proj-b",
      rootId: h.projB.roots[0]!.id,
      path: "README.md",
      intent: "permanent",
    });

    expect(openedStages).toContain("files");
    expect(h.shell.state.activeProjectId).toBe("proj-b");
    expect(h.appStore.state.currentSession?.id).toBe("sess-a");

    const view = mountProjectConfigStage(h, "proj-b", "providers");

    await waitFor(() => {
      expect(view.getByTestId("coordinator-model-picker")).toBeTruthy();
    });

    const projectGets = h.policyGetTargets.filter((id) => id !== undefined);
    expect(projectGets).toContain("proj-b");
    expect(projectGets).not.toContain("proj-a");
    expectStoredModels(view, "llama3.1");

    fireEvent.click(view.getByTestId("coordinator-model-picker"));
    fireEvent.click(await screen.findByTestId("coordinator-model-picker-option-openai-gpt-4o"));

    await waitFor(() => {
      expect(h.policyPatchTargets).toHaveLength(1);
    });
    expect(h.policyPatchTargets[0]!.projectId).toBe("proj-b");
    expect(h.storedPolicies["proj-b"]!.coordinator?.model).toBe("gpt-4o");
    expect(h.storedPolicies["proj-a"]!.coordinator?.model).toBe("gpt-4o-mini");
  });

  it("targets project B for Edit review load and write after cross-project open-source from session A", async () => {
    const h = makeHarness();
    h.appStore.actions.setCurrentSession(makeSession("sess-a", "proj-a", "/tmp/proj-a"));
    h.shell.commitStageScope({ projectId: "proj-a", sessionId: "sess-a" });

    const openedStages: string[] = [];
    registerSinks(h, openedStages);

    await openSourceLocation({
      projectId: "proj-b",
      rootId: h.projB.roots[0]!.id,
      path: "README.md",
      intent: "permanent",
    });

    expect(h.shell.state.activeProjectId).toBe("proj-b");

    const view = mountProjectConfigStage(h, "proj-b", "edit-review");

    const pathInput = (await view.findByTestId("edit-review-path-0")) as HTMLInputElement;
    expect(pathInput.value).toBe("b-only/**");
    expect(h.reviewGetTargets).toContain("proj-b");
    expect(h.reviewGetTargets).not.toContain("proj-a");

    fireEvent.input(pathInput, { target: { value: "b-edited/**" } });

    await waitFor(() => {
      expect(h.reviewPatchTargets).toHaveLength(1);
    });
    expect(h.reviewPatchTargets[0]!.projectId).toBe("proj-b");
    expect(h.storedReviews["proj-b"]!.review_paths[0]?.path).toBe("b-edited/**");
    expect(h.storedReviews["proj-a"]!.review_paths[0]?.path).toBe("a-only/**");
  });

  it("targets project B after a sidebar switch clears session A", async () => {
    const h = makeHarness();
    h.appStore.actions.setCurrentSession(makeSession("sess-a", "proj-a", "/tmp/proj-a"));
    h.shell.commitStageScope({ projectId: "proj-a", sessionId: "sess-a" });

    h.appStore.actions.clearChatForSessionSwitch();
    h.shell.beginStageSwitch({ projectId: "proj-b", kind: "cross-project" });

    const view = mountProjectConfigStage(h, "proj-b", "providers", () => "/tmp/proj-b");

    await waitFor(() => {
      expect(view.getByTestId("coordinator-model-picker")).toBeTruthy();
    });

    const projectGets = h.policyGetTargets.filter((id) => id !== undefined);
    expect(projectGets).toContain("proj-b");
    expect(projectGets).not.toContain("proj-a");
    expectStoredModels(view, "llama3.1");

    fireEvent.click(view.getByTestId("coordinator-model-picker"));
    fireEvent.click(await screen.findByTestId("coordinator-model-picker-option-openai-gpt-4o"));

    await waitFor(() => {
      expect(h.policyPatchTargets).toHaveLength(1);
    });
    expect(h.policyPatchTargets[0]!.projectId).toBe("proj-b");
    expect(h.storedPolicies["proj-b"]!.coordinator?.model).toBe("gpt-4o");
    expect(h.storedPolicies["proj-a"]!.coordinator?.model).toBe("gpt-4o-mini");
  });

  it("targets project A for same-project configuration without affecting project B", async () => {
    const h = makeHarness();
    h.appStore.actions.setCurrentSession(makeSession("sess-a", "proj-a", "/tmp/proj-a"));
    h.shell.commitStageScope({ projectId: "proj-a", sessionId: "sess-a" });

    const view = mountProjectConfigStage(h, "proj-a", "providers", () => "/tmp/proj-a");

    await waitFor(() => {
      expect(view.getByTestId("coordinator-model-picker")).toBeTruthy();
    });

    const projectGets = h.policyGetTargets.filter((id) => id !== undefined);
    expect(projectGets).toContain("proj-a");
    expect(projectGets).not.toContain("proj-b");
    expectStoredModels(view, "gpt-4o-mini");

    fireEvent.click(view.getByTestId("coordinator-model-picker"));
    fireEvent.click(await screen.findByTestId("coordinator-model-picker-option-openai-gpt-4o"));

    await waitFor(() => {
      expect(h.policyPatchTargets).toHaveLength(1);
    });
    expect(h.policyPatchTargets[0]!.projectId).toBe("proj-a");
    expect(h.storedPolicies["proj-a"]!.coordinator?.model).toBe("gpt-4o");
    expect(h.storedPolicies["proj-b"]!.coordinator?.model).toBe("llama3.1");
  });

  it("shows a change another window made to the open project, with no chat open", async () => {
    const h = makeHarness();
    h.shell.commitStageScope({ projectId: "proj-a", sessionId: "sess-a" });
    const view = mountProjectConfigStage(h, "proj-a", "edit-review", () => undefined);
    const path = async () => (await view.findByTestId("edit-review-path-0") as HTMLInputElement).value;
    expect(await path()).toBe("a-only/**");

    const review = { ...h.storedReviews["proj-a"]!, owned_review_paths: [{ path: "elsewhere/**", tool: "" }], review_paths: [{ path: "elsewhere/**", tool: "" }] };
    h.storedReviews["proj-a"] = review;
    h.appStore.actions.bumpReviewSettingsRevision();
    await waitFor(async () => expect(await path()).toBe("elsewhere/**"));
    expect(h.reviewGetTargets.every((id) => id === "proj-a")).toBe(true);
    expect(h.reviewPatchTargets).toEqual([]);
  });

  it("preserves explicit global scope without leaking a registered project id", async () => {
    const h = makeHarness();
    const settingsStore = createSettingsStore({ ...INITIAL_SETTINGS_STATE });

    const view = render(() => (
      <SettingsSectionSurface
        panel="edit-review"
        client={h.client}
        store={settingsStore}
        projects={h.projects.state.projects}
      >
        <EditReviewSettingsPanel
          client={h.client}
          appStore={h.appStore}
          settingsStore={settingsStore}
          projects={h.projects}
        />
      </SettingsSectionSurface>
    ));

    const pathInput = (await view.findByTestId("edit-review-path-0")) as HTMLInputElement;
    expect(pathInput.value).toBe("global-only/**");
    expect(h.reviewGetTargets).toEqual([undefined]);

    fireEvent.input(pathInput, { target: { value: "global-updated/**" } });

    await waitFor(() => {
      expect(h.reviewPatchTargets).toHaveLength(1);
    });
    expect(h.reviewPatchTargets[0]!.projectId).toBeUndefined();
    expect(h.storedReviews.global!.review_paths[0]?.path).toBe("global-updated/**");
    expect(h.storedReviews["proj-a"]!.review_paths[0]?.path).toBe("a-only/**");
    expect(h.storedReviews["proj-b"]!.review_paths[0]?.path).toBe("b-only/**");
  });

  it("refuses to fall back to another project when project-config references an unknown id", async () => {
    const h = makeHarness();
    h.appStore.actions.setCurrentSession(makeSession("sess-a", "proj-a", "/tmp/proj-a"));
    h.shell.commitStageScope({ projectId: "proj-a", sessionId: "sess-a" });

    const directStore = createSettingsStore({ ...INITIAL_SETTINGS_STATE });
    await loadSettingsPanel(directStore, h.client, h.projects.state.projects, "edit-review", "/tmp/proj-a", {
      alwaysProjectScope: true,
      projectId: "proj-unknown",
    });
    expect(directStore.panelError(h.client, "edit-review")).toBeTruthy();

    const view = mountProjectConfigStage(h, "proj-unknown", "edit-review", () => "/tmp/proj-a");
    await Promise.resolve();
    await Promise.resolve();

    expect(view.queryByTestId("edit-review-path-0")).toBeNull();
    expect(h.reviewGetTargets).toEqual([]);
    expect(h.reviewPatchTargets).toEqual([]);
    expect(h.storedReviews["proj-a"]!.review_paths[0]?.path).toBe("a-only/**");
    expect(h.storedReviews["proj-b"]!.review_paths[0]?.path).toBe("b-only/**");
  });
});
