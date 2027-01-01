import { stubClient } from "../../test/client-fixture.ts";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import { createSignal, flush } from "solid-js";
import { createAppStore } from "../../store/app-state.ts";
import {
  createSettingsStore,
  INITIAL_SETTINGS_STATE,
} from "../../store/settings-store.ts";
import type { ModelPolicy, ModelPolicyPatch, ProviderMeta, ReviewSettingsResponse } from "../../api/types.ts";
import { providerModel } from "../../test/provider-fixtures.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { MODELS_SETTINGS_COPY } from "../../settings/providers/models-settings-copy.ts";
import { APPROVALS_SETTINGS_COPY } from "../../settings/security/approvals-settings-copy.ts";
import { PROJECT_SETTINGS_OVERLAY_COPY } from "../../settings/security/project-settings-overlay-copy.ts";
import type { ProjectContextSection } from "../../settings/settings-nav-model.ts";
import { ProjectContextView } from "./ProjectContextView.tsx";
import { mockProjectsStore } from "../../test/projects-fixture.ts";

const emptyPolicy: ModelPolicy = {
  coordinator: { provider_id: "", model: "" },
  lite: { provider_id: "", model: "" },
  agent_pool: { selection: "round_robin", models: [] },
};

const mockClient = stubClient({
  listProviders: vi.fn(async (): Promise<{ providers: ProviderMeta[] }> => ({ providers: [] })),
  listModelRuleWarnings: vi.fn(async () => []),
  getModelPolicySettings: vi.fn(async (): Promise<ModelPolicy> => emptyPolicy),
  updateModelPolicySettings: vi.fn(async (policy) => policy),
  getProjectTrust: vi.fn(async () => ({
    project_id: "proj-1",
    surfaces: [],

    unread_count: 0,
    review: { id: "review", project_id: "proj-1", changes: [] },

  })),
  getApprovalsSettings: vi.fn(async () => ({
    scope: "project",
    rules: [],
    merged_from: [],
    approval_posture: "balanced",
    ai_rationale_enabled: true,
      never_ask: false,
    field_sources: {
      approval_posture: "default",
      ai_rationale_enabled: "default",
      never_ask: "default",
    },
    defaults: {
      approval_posture: "balanced",
      ai_rationale_enabled: true,
      never_ask: false,
    },
  })),
  updateApprovalsSettings: vi.fn(async (req) => req),
  getReviewSettings: vi.fn(async (): Promise<ReviewSettingsResponse> => ({
    scope: "project",
    review_paths: [],
    owned_review_paths: [],
    inherited_review_paths: [],
    skips: [],
    revision: "rev-0",
    merged_from: ["bundled", "project"],
  })),
  updateReviewSettings: vi.fn(async (req) => ({
    scope: "project" as const,
    review_paths: req.review_paths,
    owned_review_paths: req.review_paths,
    inherited_review_paths: [],
    skips: [],
    revision: "rev-next",
    merged_from: ["bundled", "project"],
  })),
  listMcpProviders: vi.fn(async () => []),
});

vi.mock("../../platform/connection/app-connection.ts", () => ({
  connectAppBackend: vi.fn(),
  getLycaonClient: () => mockClient,
}));

describe("ProjectContextView", () => {
  it("renders models editor with project-scope lede and Settings jump", async () => {
    const onOpenDeviceSettings = vi.fn();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const settingsStore = createSettingsStore({
      ...INITIAL_SETTINGS_STATE,
      modelPolicy: emptyPolicy,
      providers: [],
    });

    render(() => (
      <ProjectContextView
        projects={mockProjectsStore()}
        section="providers"
        onSectionChange={vi.fn()}
        projectId="proj-1"
        projectDir="/tmp/demo"
        appStore={appStore}
        settingsStore={settingsStore}
        onOpenDeviceSettings={onOpenDeviceSettings}
      />
    ));

    expect(await screen.findByTestId("models-editor")).toBeTruthy();
    expect(screen.getByTestId("project-configuration-header")).toBeTruthy();
    expect(screen.getByTestId("project-context-entry-providers").getAttribute("data-active")).toBe(
      "true",
    );
    const lede = screen.getByTestId("settings-scope-lede");
    expect(lede.getAttribute("data-scope")).toBe("project");
    expect(screen.queryByTestId("settings-scope-chip")).toBeNull();
    expect(lede.textContent).toContain(MODELS_SETTINGS_COPY.modelPolicyIntro);
    expect(screen.getByTestId("settings-scope-counterpart-hint").textContent).toBe(
      PROJECT_SETTINGS_OVERLAY_COPY.counterpartHintFromProject,
    );
    expect(screen.getByTestId("settings-scope-counterpart").textContent).toContain(
      "Settings → AI providers",
    );
    fireEvent.click(screen.getByTestId("settings-scope-counterpart"));
    expect(onOpenDeviceSettings).toHaveBeenCalledWith("providers");
    expect(screen.getByTestId("settings-scope-badge").textContent).toBe("Project");
    expect(screen.getByTestId("project-settings-override")).toBeTruthy();
  });

  it("shows the same Approvals intro as Settings with a Settings jump", async () => {
    const onOpenDeviceSettings = vi.fn();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const settingsStore = createSettingsStore({
      ...INITIAL_SETTINGS_STATE,
      approvals: {
        scope: "project",
        rules: [],
        managed_rules: [],
        merged_from: [],
        approval_posture: "balanced",
        ai_rationale_enabled: true,
        never_ask: false,
        field_sources: {
          approval_posture: "default",
          ai_rationale_enabled: "default",
          never_ask: "default",
        },
        defaults: {
          approval_posture: "balanced",
          ai_rationale_enabled: true,
          never_ask: false,
        },
      },
    });

    render(() => (
      <ProjectContextView
        projects={mockProjectsStore()}
        section="approvals"
        onSectionChange={vi.fn()}
        projectId="proj-1"
        projectDir="/tmp/demo"
        appStore={appStore}
        settingsStore={settingsStore}
        onOpenDeviceSettings={onOpenDeviceSettings}
      />
    ));

    expect(await screen.findByTestId("approvals-settings")).toBeTruthy();
    flush(() => fireEvent.click(screen.getByTestId("approvals-tab-ask")));
    const lede = screen.getByTestId("settings-scope-lede");
    expect(lede.getAttribute("data-scope")).toBe("project");
    expect(lede.textContent).toContain(APPROVALS_SETTINGS_COPY.intro);
    fireEvent.click(screen.getByTestId("settings-scope-counterpart"));
    expect(onOpenDeviceSettings).toHaveBeenCalledWith("approvals");
  });

  it("exits via the top-right close control", async () => {
    const onClose = vi.fn();
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const settingsStore = createSettingsStore({
      ...INITIAL_SETTINGS_STATE,
      modelPolicy: emptyPolicy,
      providers: [],
    });

    render(() => (
      <ProjectContextView
        projects={mockProjectsStore()}
        section="providers"
        onSectionChange={vi.fn()}
        projectId="proj-1"
        projectDir="/tmp/demo"
        appStore={appStore}
        settingsStore={settingsStore}
        onClose={onClose}
      />
    ));

    expect(await screen.findByTestId("settings-stage-close")).toBeTruthy();
    fireEvent.click(screen.getByTestId("settings-stage-close"));
    expect(onClose).toHaveBeenCalledOnce();
  });

  it("keeps the header, tabs, and close control mounted across a tab change", async () => {
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const settingsStore = createSettingsStore({
      ...INITIAL_SETTINGS_STATE,
      modelPolicy: emptyPolicy,
      providers: [],
    });
    const [section, setSection] = createSignal<ProjectContextSection>("providers");

    render(() => (
      <ProjectContextView
        projects={mockProjectsStore()}
        section={section()}
        onSectionChange={setSection}
        projectId="proj-1"
        projectDir="/tmp/demo"
        appStore={appStore}
        settingsStore={settingsStore}
        onClose={vi.fn()}
      />
    ));

    const header = await screen.findByTestId("project-configuration-header");
    const panel = header.closest(".den-settings-panel");
    expect(panel).toBeTruthy();
    const bootBefore = panel!.getAttribute("data-boot");

    flush(() => fireEvent.click(screen.getByTestId("project-context-entry-approvals")));

    // Retained tabs preserve element identity.
    expect(screen.getByTestId("project-configuration-header")).toBe(header);
    expect(screen.getByTestId("settings-stage-close").closest(".den-settings-panel")).toBe(
      panel,
    );
    expect(screen.getByTestId("project-context-entry-approvals").getAttribute("data-active")).toBe(
      "true",
    );
    // Tab changes retain the prepared stage.
    expect(panel!.getAttribute("data-boot")).toBe(bootBefore);
    expect(await screen.findByTestId("approvals-settings")).toBeTruthy();
  });

  it("flushes pending model and edit-review edits when leaving ProjectContextView within 400 ms", async () => {
    const project = wireProject("/tmp/project-flush");
    const providers: ProviderMeta[] = [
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
        models: [providerModel("gpt-4o-mini")],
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
    const projectPolicy: ModelPolicy = {
      coordinator: { provider_id: "openai", model: "gpt-4o-mini" },
      lite: { provider_id: "openai", model: "gpt-4o-mini" },
      agent_pool: { selection: "round_robin", models: [] },
    };
    const updateModelPolicy = vi.fn(async (patch: ModelPolicyPatch): Promise<ModelPolicy> => ({
      ...projectPolicy,
      lite: patch.lite ?? projectPolicy.lite,
    }));
    const updateReview = vi.fn(async (req: { review_paths: Array<{ tool?: string; path: string }> }) => ({
      scope: "project" as const,
      review_paths: req.review_paths,
      owned_review_paths: req.review_paths,
      inherited_review_paths: [],
      skips: [],
      revision: "rev-2",
      merged_from: ["bundled", "project"],
    }));

    vi.mocked(mockClient.listProviders).mockResolvedValue({ providers });
    vi.mocked(mockClient.getModelPolicySettings).mockResolvedValue(projectPolicy);
    vi.mocked(mockClient.updateModelPolicySettings).mockImplementation(updateModelPolicy);
    vi.mocked(mockClient.getReviewSettings).mockResolvedValue({
      scope: "project",
      review_paths: [{ tool: "write", path: "src/a.ts" }],
      owned_review_paths: [{ tool: "write", path: "src/a.ts" }],
      inherited_review_paths: [],
      skips: [],
      revision: "rev-1",
      merged_from: ["bundled", "project"],
    });
    vi.mocked(mockClient.updateReviewSettings).mockImplementation(updateReview);

    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const deviceStore = createSettingsStore({
      ...INITIAL_SETTINGS_STATE,
      providers,
    });

    try {
      const modelsView = render(() => (
        <ProjectContextView
          projects={mockProjectsStore([project])}
          section="providers"
          onSectionChange={vi.fn()}
          projectId={project.id}
          projectDir="/tmp/project-flush"
          appStore={appStore}
          settingsStore={deviceStore}
        />
      ));
      const litePicker = await screen.findByTestId("lite-model-picker");
      vi.useFakeTimers();
      fireEvent.click(litePicker);
      await vi.advanceTimersByTimeAsync(0);
      fireEvent.click(screen.getByTestId("lite-model-picker-option-ollama-llama3.1"));
      await vi.advanceTimersByTimeAsync(100);
      expect(updateModelPolicy).not.toHaveBeenCalled();

      modelsView.unmount();
      expect(updateModelPolicy).toHaveBeenCalledTimes(1);
      expect(updateModelPolicy).toHaveBeenCalledWith(
        { lite: { provider_id: "ollama", model: "llama3.1" } },
        project.id,
      );

      vi.useRealTimers();
      const reviewView = render(() => (
        <ProjectContextView
          projects={mockProjectsStore([project])}
          section="edit-review"
          onSectionChange={vi.fn()}
          projectId={project.id}
          projectDir="/tmp/project-flush"
          appStore={appStore}
          settingsStore={deviceStore}
        />
      ));
      const pathInput = (await screen.findByTestId("edit-review-path-0")) as HTMLInputElement;
      vi.useFakeTimers();
      fireEvent.input(pathInput, { target: { value: "src/flushed.ts" } });
      flush();
      await vi.advanceTimersByTimeAsync(100);
      expect(updateReview).not.toHaveBeenCalled();

      reviewView.unmount();
      expect(updateReview).toHaveBeenCalledTimes(1);
      expect(updateReview).toHaveBeenCalledWith(
        {
          review_paths: [{ tool: "write", path: "src/flushed.ts" }],
          expected_revision: "rev-1",
        },
        project.id,
      );
    } finally {
      vi.useRealTimers();
    }
  });
});
