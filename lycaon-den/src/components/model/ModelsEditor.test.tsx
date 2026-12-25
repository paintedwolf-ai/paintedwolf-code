import { stubClient } from "../../test/client-fixture.ts";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { ModelsEditor } from "./ModelsEditor.tsx";
import { createAppStore } from "../../store/app-state.ts";
import { createSettingsStore } from "../../store/settings-store.ts";
import { LycaonApiError } from "../../api/http.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import type { ModelPolicy, ModelPolicyPatch, ProviderMeta } from "../../api/types.ts";
import type { LycaonClient } from "../../api/client.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { providerModel } from "../../test/provider-fixtures.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { assertNamedControl } from "../../test/controls.ts";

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
  {
    id: "fireworks",
    kind: "fireworks",
    label: "Fireworks",
    base_url: "https://api.fireworks.ai/inference/v1",
    configured: false,
    ready_to_assign: false,
    credential_present: false,
    credential_source: "none",
    requires_api_key: true,
    features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
    models: [providerModel("accounts/fireworks/models/llama-v3p1-70b-instruct")],
  },
];

const policy: ModelPolicy = {
  coordinator: { provider_id: "openai", model: "gpt-4o-mini" },
  lite: { provider_id: "openai", model: "gpt-4o-mini" },
  lists_version: "v1", agent_pool: {
    selection: "round_robin",
    models: [{ provider_id: "openai", model: "gpt-4o-mini" }],
  },
};

function mockClient(overrides: Partial<LycaonClient> = {}) {
  return stubClient({
    updateModelPolicySettings: vi.fn(),
    getModelPolicySettings: vi.fn().mockResolvedValue(policy),
    replaceProviderCredential: vi.fn(),
    deleteProviderCredential: vi.fn(),
    listProviders: vi.fn(),
    testProvider: vi.fn(),
    ...overrides,
  });
}

function saveAssignments(store: ReturnType<typeof createSettingsStore>) {
  return vi.fn(async (patch: ModelPolicyPatch): Promise<ModelPolicy> => {
    const current = store.state.modelPolicy;
    if (!current) throw new Error("Missing project policy");
    return {
      ...current,
      coordinator: patch.coordinator === undefined ? current.coordinator : patch.coordinator ?? undefined,
      lite: patch.lite === undefined ? current.lite : patch.lite ?? undefined,
      agent_pool: patch.agent_pool ?? current.agent_pool,
    };
  });
}

function renderEditor(
  settingsStore: ReturnType<typeof createSettingsStore>,
  client: LycaonClient = mockClient(),
) {
  const appStore = createAppStore();
  return render(() => (
    <ModelsEditor
      projects={mockProjectsStore([wireProject("/tmp/demo")])}
      client={client}
      appStore={appStore}
      settingsStore={settingsStore}
      projectDir="/tmp/demo"
    />
  ));
}

describe("ModelsEditor", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("shows main override off and hides editors for an empty project overlay", async () => {
    const emptyPolicy: ModelPolicy = {
      coordinator: { provider_id: "", model: "" },
      lite: { provider_id: "", model: "" },
      lists_version: "v1", agent_pool: { selection: "first", models: [] },
    };
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicy: emptyPolicy,
    });
    const client = mockClient({
      updateModelPolicySettings: saveAssignments(settingsStore),
    });

    const { getByTestId, queryByTestId } = renderEditor(settingsStore, client);

    await waitFor(() => {
      expect(getByTestId("project-settings-override")).toBeTruthy();
    });
    expect(getByTestId("settings-scope-badge").textContent).toBe("Project");
    expect(getByTestId("project-settings-override").getAttribute("data-enabled")).toBe(
      "false",
    );
    expect(queryByTestId("coordinator-model-picker")).toBeNull();
    // Empty overlay does not PUT.
    vi.useFakeTimers();
    await vi.advanceTimersByTimeAsync(400);
    expect(client.updateModelPolicySettings).not.toHaveBeenCalled();
  });

  it("edits only the selected project role even when device roles are unavailable", async () => {
    const empty: ModelPolicy = { lists_version: "v1", agent_pool: { selection: "round_robin", models: [] } };
    const stale = { provider_id: "removed", model: "missing" };
    const settingsStore = createSettingsStore({ providers: catalog, modelPolicy: empty });
    const save = saveAssignments(settingsStore);
    const client = mockClient({
      getModelPolicySettings: vi.fn().mockResolvedValue({
        coordinator: stale, lite: stale, lists_version: "v1", agent_pool: { selection: "random", models: [stale] },
      }),
      updateModelPolicySettings: save,
    });
    const { getByTestId, queryByTestId } = renderEditor(settingsStore, client);
    await waitFor(() => expect(getByTestId("project-override-summary").textContent).toContain("missing"));
    fireEvent.click(getByTestId("project-override-toggle"));
    await screen.findByTestId("coordinator-model-picker");
    fireEvent.click(getByTestId("project-override-toggle"));
    await waitFor(() => expect(queryByTestId("coordinator-model-picker")).toBeNull());
    expect(save).not.toHaveBeenCalled();
    fireEvent.click(getByTestId("project-override-toggle"));
    fireEvent.click(await screen.findByTestId("coordinator-model-picker"));
    fireEvent.click(await screen.findByTestId("coordinator-model-picker-option-ollama-llama3.1"));
    const coordinator = { provider_id: "ollama", model: "llama3.1" };
    await waitFor(() => expect(settingsStore.state.modelPolicy?.coordinator).toEqual(coordinator));
    expect(save.mock.calls.map(([patch]) => patch)).toEqual([{ coordinator, lists_version: "v1" }]);
    fireEvent.click(getByTestId("project-override-toggle"));
    await waitFor(() => expect(queryByTestId("coordinator-model-picker")).toBeNull());
    expect(settingsStore.state.modelPolicy?.coordinator).toBeUndefined();
  });

  it("shows summarizer model slot when override is on", async () => {
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicy: policy,
    });

    const { getByTestId } = renderEditor(settingsStore);

    await waitFor(() => {
      expect(getByTestId("lite-model-picker")).toBeTruthy();
    });
  });

  it("shows role and worker pickers when override is on", async () => {
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicy: policy,
    });

    const { getByTestId, queryByTestId } = renderEditor(settingsStore);

    await waitFor(() => {
      expect(getByTestId("lite-model-picker")).toBeTruthy();
      expect(getByTestId("coordinator-model-picker")).toBeTruthy();
      expect(getByTestId("worker-model-picker")).toBeTruthy();
    });
    expect(getByTestId("models-role-section")).toBeTruthy();
    expect(getByTestId("models-worker-section")).toBeTruthy();
    expect(queryByTestId("models-worker-pool-panel")).toBeNull();
    expect(queryByTestId("pool-add-row")).toBeNull();
    expect(queryByTestId("routing-coordinator-model-picker")).toBeNull();
  });

  it("shows the saved coordinator model in the picker", async () => {
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicy: policy,
    });

    const { getByTestId } = renderEditor(settingsStore);

    await waitFor(() => {
      const picker = getByTestId("coordinator-model-picker");
      expect(picker.getAttribute("data-value")).toContain("openai");
      expect(picker.getAttribute("data-value")).toContain("gpt-4o-mini");
    });
  });

  it("reveals worker pool controls and auto-saves when the pool toggle is on", async () => {
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicy: policy,
    });
    const client = mockClient({
      updateModelPolicySettings: saveAssignments(settingsStore),
    });

    const { getByTestId, queryByTestId } = renderEditor(settingsStore, client);

    await waitFor(() => getByTestId("models-worker-pool-toggle"));
    expect(queryByTestId("models-worker-pool-panel")).toBeNull();

    fireEvent.click(getByTestId("models-worker-pool-toggle"));

    await waitFor(
      () => {
        expect(getByTestId("models-worker-pool-panel")).toBeTruthy();
        expect(getByTestId("pool-add-row")).toBeTruthy();
      },
    );

    await waitFor(
      () => {
        expect(client.updateModelPolicySettings).toHaveBeenCalled();
      },
    );
    expect(queryByTestId("models-save")).toBeNull();
  });

  it("auto-saves lite model slot changes", async () => {
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicy: policy,
    });
    const client = mockClient({
      updateModelPolicySettings: saveAssignments(settingsStore),
    });

    const { getByTestId } = renderEditor(settingsStore, client);

    await waitFor(() => getByTestId("lite-model-picker"));
    fireEvent.click(getByTestId("lite-model-picker"));
    await waitFor(() => {
      expect(screen.getByTestId("lite-model-picker-list")).toBeTruthy();
    });
    fireEvent.click(
      screen.getByTestId("lite-model-picker-option-ollama-llama3.1"),
    );

    await waitFor(
      () => {
        expect(client.updateModelPolicySettings).toHaveBeenCalled();
      },
    );
  });

  it("keeps ModelPolicyPanel mounted across successive field edits", async () => {
    // Use a fresh policy because the settings store mutates its input object.
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicy: {
        coordinator: { provider_id: "openai", model: "gpt-4o-mini" },
        lite: { provider_id: "openai", model: "gpt-4o-mini" },
        lists_version: "v1", agent_pool: {
          selection: "round_robin",
          models: [{ provider_id: "openai", model: "gpt-4o-mini" }],
        },
      },
    });
    const client = mockClient({
      updateModelPolicySettings: saveAssignments(settingsStore),
    });

    const { getByTestId } = renderEditor(settingsStore, client);

    await waitFor(() => getByTestId("lite-model-picker"));
    // Every edit yields a new draft object; the panel's DOM must survive two edits.
    const panelBefore = getByTestId("model-policy-panel");

    fireEvent.click(getByTestId("lite-model-picker"));
    await waitFor(() => screen.getByTestId("lite-model-picker-list"));
    fireEvent.click(
      screen.getByTestId("lite-model-picker-option-ollama-llama3.1"),
    );
    await waitFor(
      () => expect(client.updateModelPolicySettings).toHaveBeenCalledTimes(1),
    );
    expect(getByTestId("model-policy-panel")).toBe(panelBefore);

    await waitFor(() => expect((getByTestId("coordinator-model-picker") as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(getByTestId("coordinator-model-picker"));
    await waitFor(() => screen.getByTestId("coordinator-model-picker-list"));
    fireEvent.click(
      screen.getByTestId("coordinator-model-picker-option-ollama-llama3.1"),
    );
    await waitFor(
      () => expect(client.updateModelPolicySettings).toHaveBeenCalledTimes(2),
    );
    expect(getByTestId("model-policy-panel")).toBe(panelBefore);
  });

  it("does not persist when the provider list changes", async () => {
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicy: policy,
    });
    const client = mockClient({
      updateModelPolicySettings: saveAssignments(settingsStore),
    });

    renderEditor(settingsStore, client);
    await waitFor(() => screen.getByTestId("coordinator-model-picker"));
    vi.useFakeTimers();
    settingsStore.actions.setProviders({ providers: [] });
    await vi.advanceTimersByTimeAsync(400);
    expect(client.updateModelPolicySettings).not.toHaveBeenCalled();
  });

  it("reloads stored project settings when auto-save or override clear conflicts", async () => {
    const fresher: ModelPolicy = {
      ...policy,
      coordinator: { provider_id: "ollama", model: "llama3.1" },
      lists_version: "v2",
    };
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicy: { ...policy },
    });
    const conflict = new LycaonApiError("changed", 409, API_ERROR_CODE.SETTINGS_CHANGED);
    const getModelPolicySettings = vi.fn(async (projectId?: string) => (
      projectId ? fresher : policy
    ));
    const updateModelPolicySettings = vi.fn().mockRejectedValue(conflict);
    const client = mockClient({ getModelPolicySettings, updateModelPolicySettings });

    const { getByTestId } = renderEditor(settingsStore, client);

    await waitFor(() => getByTestId("lite-model-picker"));
    fireEvent.click(getByTestId("lite-model-picker"));
    await waitFor(() => screen.getByTestId("lite-model-picker-list"));
    fireEvent.click(screen.getByTestId("lite-model-picker-option-ollama-llama3.1"));

    await waitFor(() => expect(settingsStore.state.modelPolicy?.lists_version).toBe("v2"));
    expect(settingsStore.state.error).toBe("changed");

    fireEvent.click(getByTestId("project-override-toggle"));
    await waitFor(() => expect(updateModelPolicySettings).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(getModelPolicySettings).toHaveBeenCalledWith(expect.any(String)));
  });

  it("saves thinking overrides with lists_version and reloads on conflict", async () => {
    const ref = { provider_id: "openai", model: "gpt-4o-mini" };
    const withThinking: ModelPolicy = {
      ...policy,
      thinking_overrides: [{ ...ref, mode: "application" }],
    };
    const cleared: ModelPolicy = {
      ...policy,
      thinking_overrides: [],
      lists_version: "v2",
    };
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicy: withThinking,
    });
    const updateModelPolicySettings = vi.fn()
      .mockResolvedValueOnce(cleared)
      .mockRejectedValueOnce(new LycaonApiError("changed", 409, API_ERROR_CODE.SETTINGS_CHANGED));
    const getModelPolicySettings = vi.fn(async (projectId?: string) => (
      projectId ? { ...cleared, lists_version: "v3" } : policy
    ));
    const client = mockClient({ getModelPolicySettings, updateModelPolicySettings });

    renderEditor(settingsStore, client);

    await waitFor(() => screen.getByTestId("thinking-overrides-toggle"));
    fireEvent.click(assertNamedControl(screen.getByTestId("thinking-overrides-toggle"), "checkbox"));
    await waitFor(() => expect(updateModelPolicySettings).toHaveBeenCalledWith(
      { thinking_overrides: [], lists_version: "v1" },
      expect.any(String),
    ));
    expect(settingsStore.state.modelPolicy?.lists_version).toBe("v2");

    settingsStore.actions.setModelPolicy({ ...withThinking, lists_version: "v2" });
    await waitFor(() => screen.getByTestId("thinking-overrides-toggle"));
    fireEvent.click(assertNamedControl(screen.getByTestId("thinking-overrides-toggle"), "checkbox"));
    await waitFor(() => expect(settingsStore.state.modelPolicy?.lists_version).toBe("v3"));
  });
});
