import { createSignal, flush } from "solid-js";
import { stubClient } from "../../test/client-fixture.ts";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { ModelsEditor } from "./ModelsEditor.tsx";
import { createAppStore } from "../../store/app-state.ts";
import { createSettingsStore } from "../../store/settings-store.ts";
import type { ModelPolicy, ModelPolicyPatch, ProviderMeta } from "../../api/types.ts";
import { APP_SCOPE, noticeScopeKey } from "../../notices/notice-scope.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import type { LycaonClient } from "../../api/client.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { providerModel } from "../../test/provider-fixtures.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";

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
  agent_pool: {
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
  const project = wireProject("/tmp/demo");
  return render(() => (
    <ModelsEditor
      projects={mockProjectsStore([project])}
      client={client}
      appStore={appStore}
      settingsStore={settingsStore}
      projectId={project.id}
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
      agent_pool: { selection: "first", models: [] },
    };
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicyProjectId: "proj-1",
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
    const empty: ModelPolicy = { agent_pool: { selection: "round_robin", models: [] } };
    const stale = { provider_id: "removed", model: "missing" };
    const settingsStore = createSettingsStore({ providers: catalog, modelPolicyProjectId: "proj-1", modelPolicy: empty });
    const save = saveAssignments(settingsStore);
    const client = mockClient({
      getModelPolicySettings: vi.fn().mockResolvedValue({
        coordinator: stale, lite: stale, agent_pool: { selection: "random", models: [stale] },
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
    expect(save.mock.calls.map(([patch]) => patch)).toEqual([{ coordinator }]);
    fireEvent.click(getByTestId("project-override-toggle"));
    await waitFor(() => expect(queryByTestId("coordinator-model-picker")).toBeNull());
    expect(settingsStore.state.modelPolicy?.coordinator).toBeUndefined();
  });

  it("shows summarizer model slot when override is on", async () => {
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicyProjectId: "proj-1",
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
      modelPolicyProjectId: "proj-1",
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
      modelPolicyProjectId: "proj-1",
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
      modelPolicyProjectId: "proj-1",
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
      modelPolicyProjectId: "proj-1",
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
      modelPolicyProjectId: "proj-1",
      modelPolicy: {
        coordinator: { provider_id: "openai", model: "gpt-4o-mini" },
        lite: { provider_id: "openai", model: "gpt-4o-mini" },
        agent_pool: {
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
      modelPolicyProjectId: "proj-1",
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

  it("does not repeatedly save an empty worker pool row across delays with fresh server responses", async () => {
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicyProjectId: "proj-1",
      modelPolicy: {
        coordinator: { provider_id: "openai", model: "gpt-4o-mini" },
        lite: { provider_id: "openai", model: "gpt-4o-mini" },
        agent_pool: {
          selection: "round_robin",
          models: [
            { provider_id: "openai", model: "gpt-4o-mini" },
            { provider_id: "ollama", model: "llama3.1" },
          ],
        },
      },
    });
    const save = vi.fn(async (patch: ModelPolicyPatch): Promise<ModelPolicy> => {
      const current = settingsStore.state.modelPolicy!;
      return {
        coordinator: patch.coordinator === undefined
          ? (current.coordinator ? { ...current.coordinator } : undefined)
          : patch.coordinator ?? undefined,
        lite: patch.lite === undefined
          ? (current.lite ? { ...current.lite } : undefined)
          : patch.lite ?? undefined,
        agent_pool: {
          selection: (patch.agent_pool ?? current.agent_pool).selection,
          models: (patch.agent_pool ?? current.agent_pool).models.map((m) => ({ ...m })),
        },
      };
    });
    const client = mockClient({ updateModelPolicySettings: save });

    const { getByTestId } = renderEditor(settingsStore, client);
    await waitFor(() => getByTestId("pool-add-row"));

    vi.useFakeTimers();
    fireEvent.click(getByTestId("pool-add-row"));
    for (let step = 0; step < 5; step += 1) {
      await vi.advanceTimersByTimeAsync(400);
    }
    expect(save).not.toHaveBeenCalled();

    // Editing another role while the empty worker row remains saves once, not in a loop.
    fireEvent.click(getByTestId("lite-model-picker"));
    await vi.advanceTimersByTimeAsync(0);
    fireEvent.click(screen.getByTestId("lite-model-picker-option-ollama-llama3.1"));
    for (let step = 0; step < 5; step += 1) {
      await vi.advanceTimersByTimeAsync(400);
    }
    expect(save).toHaveBeenCalledTimes(1);
    expect(save.mock.calls[0]?.[0]).toEqual({
      lite: { provider_id: "ollama", model: "llama3.1" },
    });
  });

  it("flushes a pending project model edit for the original project when unmounted within 400 ms", async () => {
    const projectA = wireProject("/tmp/project-a");
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicyProjectId: "proj-1",
      modelPolicy: policy,
    });
    const save = saveAssignments(settingsStore);
    const client = mockClient({ updateModelPolicySettings: save });

    const view = render(() => (
      <ModelsEditor
        projects={mockProjectsStore([projectA])}
        client={client}
        appStore={createAppStore()}
        settingsStore={settingsStore}
        projectId={projectA.id}
      />
    ));
    await waitFor(() => view.getByTestId("lite-model-picker"));

    vi.useFakeTimers();
    fireEvent.click(view.getByTestId("lite-model-picker"));
    await vi.advanceTimersByTimeAsync(0);
    fireEvent.click(screen.getByTestId("lite-model-picker-option-ollama-llama3.1"));
    await vi.advanceTimersByTimeAsync(100);
    expect(save).not.toHaveBeenCalled();

    view.unmount();
    expect(save).toHaveBeenCalledTimes(1);
    expect(save).toHaveBeenCalledWith(
      { lite: { provider_id: "ollama", model: "llama3.1" } },
      projectA.id,
    );
  });

  it("cancels a pending edit when the project override is turned off before unmount", async () => {
    const projectA = wireProject("/tmp/project-a");
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicyProjectId: "proj-1",
      modelPolicy: policy,
    });
    const save = saveAssignments(settingsStore);
    const client = mockClient({ updateModelPolicySettings: save });

    const view = render(() => (
      <ModelsEditor
        projects={mockProjectsStore([projectA])}
        client={client}
        appStore={createAppStore()}
        settingsStore={settingsStore}
        projectId={projectA.id}
      />
    ));
    await waitFor(() => view.getByTestId("lite-model-picker"));

    vi.useFakeTimers();
    fireEvent.click(view.getByTestId("lite-model-picker"));
    await vi.advanceTimersByTimeAsync(0);
    fireEvent.click(screen.getByTestId("lite-model-picker-option-ollama-llama3.1"));
    await vi.advanceTimersByTimeAsync(100);

    fireEvent.click(view.getByTestId("project-override-toggle"));
    await vi.advanceTimersByTimeAsync(0);
    view.unmount();

    expect(save).toHaveBeenCalledTimes(1);
    expect(save).toHaveBeenCalledWith(
      {
        coordinator: null,
        lite: null,
        agent_pool: { selection: "round_robin", models: [] },
      },
      projectA.id,
    );
  });

  it("shows project B's policy and does not save to B when switching from A while A's save is in flight", async () => {
    const projectA = wireProject("/tmp/project-a", "proj-a", "project-a");
    const projectB = wireProject("/tmp/project-b", "proj-b", "project-b");
    const policyA: ModelPolicy = {
      coordinator: { provider_id: "openai", model: "gpt-4o-mini" },
      lite: { provider_id: "openai", model: "gpt-4o-mini" },
      agent_pool: { selection: "round_robin", models: [{ provider_id: "openai", model: "gpt-4o-mini" }] },
    };
    const policyB: ModelPolicy = {
      coordinator: { provider_id: "openai", model: "gpt-4o" },
      lite: { provider_id: "openai", model: "gpt-4o" },
      agent_pool: { selection: "round_robin", models: [{ provider_id: "openai", model: "gpt-4o" }] },
    };
    const settingsStore = createSettingsStore({
      providers: catalog,
      modelPolicyProjectId: projectA.id,
      modelPolicy: policyA,
    });

    let resolveSaveA!: (value: ModelPolicy) => void;
    const save = vi.fn((_patch: ModelPolicyPatch, projectId?: string) => {
      if (projectId === projectA.id) {
        return new Promise<ModelPolicy>((resolve) => { resolveSaveA = resolve; });
      }
      return Promise.resolve(policyB);
    });
    const client = mockClient({ updateModelPolicySettings: save });

    const [projectId, setProjectId] = createSignal(projectA.id);
    const view = render(() => (
      <ModelsEditor
        projects={mockProjectsStore([projectA, projectB])}
        client={client}
        appStore={createAppStore()}
        settingsStore={settingsStore}
        projectId={projectId()}
      />
    ));
    await waitFor(() => view.getByTestId("lite-model-picker"));

    vi.useFakeTimers();
    fireEvent.click(view.getByTestId("lite-model-picker"));
    await vi.advanceTimersByTimeAsync(0);
    fireEvent.click(screen.getByTestId("lite-model-picker-option-ollama-llama3.1"));
    await vi.advanceTimersByTimeAsync(450);
    expect(save).toHaveBeenCalledTimes(1);
    expect(save).toHaveBeenLastCalledWith(
      { lite: { provider_id: "ollama", model: "llama3.1" } },
      projectA.id,
    );

    // Switch to project B before B's policy arrives, then deliver B's policy.
    setProjectId(projectB.id);
    flush();
    settingsStore.actions.setModelPolicy(policyB, projectB.id);
    flush();

    // Finish A's save and advance past autosave debounce.
    resolveSaveA({
      ...policyA,
      lite: { provider_id: "ollama", model: "llama3.1" },
    });
    await Promise.resolve();
    await Promise.resolve();
    flush();
    await vi.advanceTimersByTimeAsync(450);

    expect(view.getByTestId("coordinator-model-picker").getAttribute("data-value")).toContain("gpt-4o");
    expect(view.getByTestId("lite-model-picker").getAttribute("data-value")).toContain("gpt-4o");
    expect(view.getByTestId("lite-model-picker").getAttribute("data-value")).not.toContain("llama3.1");
    expect(save).toHaveBeenCalledTimes(1);
    view.unmount();
  });

  it("saves an edit made just before a project change for its own project and names that project when it fails", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    try {
      const save = vi.fn().mockRejectedValue(new Error("disk full"));
      const f = await renderTwoProjects(save);
      await f.chooseLite("ollama-llama3.1");
      expect(save).not.toHaveBeenCalled();

      f.open(f.projectB.id);
      expect(save).toHaveBeenCalledTimes(1);
      expect(save).toHaveBeenCalledWith({ lite: { provider_id: "ollama", model: "llama3.1" } }, f.projectA.id);
      f.settingsStore.actions.setModelPolicy(policyOf("gpt-4o"), f.projectB.id);
      await vi.advanceTimersByTimeAsync(900);

      expect(notices.index().get(noticeScopeKey(APP_SCOPE))).toMatchObject([
        { title: "Failed to save Model policy (project-a)", message: "disk full" },
      ]);
      expect(f.settingsStore.state.error).toBeUndefined();
      expect(f.lite()).toContain("gpt-4o");
      expect(save).toHaveBeenCalledTimes(1);

      // The refused choice is still there for the person to send again.
      f.open(f.projectA.id);
      f.settingsStore.actions.setModelPolicy(policyOf("gpt-4o-mini"), f.projectA.id);
      flush();
      expect(f.lite()).toContain("llama3.1");
      f.view.unmount();
    } finally {
      registerNoticePublisher(null);
    }
  });

  it("keeps a chosen model through another window's change and sends only that choice", async () => {
    const save = vi.fn(async (_patch: ModelPolicyPatch, _projectId?: string) => ({
      ...policyOf("gpt-4o"),
      lite: { provider_id: "ollama", model: "llama3.1" },
    }));
    const f = await renderTwoProjects(save);
    await f.chooseLite("ollama-llama3.1");
    f.settingsStore.actions.setModelPolicy(policyOf("gpt-4o"), f.projectA.id);
    flush();
    expect(f.lite()).toContain("llama3.1");
    await vi.advanceTimersByTimeAsync(450);
    expect(save.mock.calls).toEqual([
      [{ lite: { provider_id: "ollama", model: "llama3.1" } }, f.projectA.id],
    ]);
    flush();
    expect(f.lite()).toContain("llama3.1");
    expect(f.view.getByTestId("coordinator-model-picker").getAttribute("data-value")).toMatch(/gpt-4o$/);
    f.view.unmount();
  });

  it("shows project A's models again after a switch to B and back before B has answered", async () => {
    const f = await renderTwoProjects(vi.fn());
    f.open(f.projectB.id);
    expect(f.view.queryByTestId("lite-model-picker")).toBeNull();
    expect(f.view.getByTestId("project-settings-override").getAttribute("data-enabled")).toBe("false");
    f.open(f.projectA.id);
    expect(f.lite()).toContain("gpt-4o-mini");
    f.view.unmount();
  });
});

function policyOf(model: string): ModelPolicy {
  const ref = { provider_id: "openai", model };
  return { coordinator: ref, lite: ref, agent_pool: { selection: "round_robin", models: [ref] } };
}

async function renderTwoProjects(updateModelPolicySettings: LycaonClient["updateModelPolicySettings"]) {
  const projectA = wireProject("/tmp/project-a", "proj-a", "project-a");
  const projectB = wireProject("/tmp/project-b", "proj-b", "project-b");
  const settingsStore = createSettingsStore({
    providers: catalog,
    modelPolicyProjectId: projectA.id,
    modelPolicy: policyOf("gpt-4o-mini"),
  });
  const client = mockClient({ updateModelPolicySettings });
  const [projectId, setProjectId] = createSignal(projectA.id);
  const view = render(() => (
    <ModelsEditor
      projects={mockProjectsStore([projectA, projectB])}
      client={client}
      appStore={createAppStore()}
      settingsStore={settingsStore}
      projectId={projectId()}
    />
  ));
  await waitFor(() => view.getByTestId("lite-model-picker"));
  vi.useFakeTimers();
  return {
    projectA,
    projectB,
    settingsStore,
    view,
    lite: () => view.getByTestId("lite-model-picker").getAttribute("data-value"),
    open: (id: string) => { setProjectId(id); flush(); },
    chooseLite: async (option: string) => {
      fireEvent.click(view.getByTestId("lite-model-picker"));
      await vi.advanceTimersByTimeAsync(0);
      fireEvent.click(screen.getByTestId(`lite-model-picker-option-${option}`));
      flush();
    },
  };
}
