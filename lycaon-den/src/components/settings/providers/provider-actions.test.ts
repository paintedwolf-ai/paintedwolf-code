import { createRoot, createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../../api/client.ts";
import type { ProviderMeta } from "../../../api/types.ts";
import { createSettingsStore } from "../../../store/settings-store.ts";
import { includedProvider } from "../../../test/local-generation-fixture.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import { providerModel } from "../../../test/provider-fixtures.ts";
import { createProviderActions as rawCreateProviderActions } from "./provider-actions.ts";
import { emptyForm } from "./provider-form-model.ts";

function createProviderActions(options: Parameters<typeof rawCreateProviderActions>[0]) {
  return createRoot(() => rawCreateProviderActions(options));
}

function setup(
  client: Partial<LycaonClient> | (() => Partial<LycaonClient>) = {},
  overrideProvider?: ProviderMeta,
) {
  const provider: ProviderMeta = overrideProvider ?? {
    ...includedProvider(),
    base_url: "http://localhost:8123",
    configured_models: [providerModel("initial-model")],
  };
  const store = createSettingsStore({ providers: [provider] });
  const actions = createProviderActions({
    client: () => (typeof client === "function" ? client() : client) as LycaonClient,
    providers: () => store.state.providers,
    settingsStore: () => store,
    form: emptyForm,
    setForm: vi.fn(),
    kinds: () => [],
    selectedTemplate: () => undefined,
    existingIds: () => new Set(),
    selectedId: () => null,
    setSelectedId: vi.fn(),
    setShowAddForm: vi.fn(),
    notifyAddOpenChange: vi.fn(),
    removeProviderFromSettings: vi.fn(),
  });
  const dispose = createRoot(dispose => {
    actions.observeProviders();
    return dispose;
  });
  return { provider, store, actions, dispose };
}

describe("provider actions", () => {
  it("seeds catalog drafts and preserves typed edits during host refresh", () => {
    const { provider, store, actions, dispose } = setup();
    try {
      flush();
      expect(actions.card(provider.id)).toMatchObject({
        baseUrl: provider.base_url,
        models: "initial-model",
      });
      actions.patchCard(provider.id, { baseUrl: "http://localhost:9123", models: "typed-model" });
      expect(actions.card(provider.id).models).toBe("typed-model");
      const added = { ...provider, id: "new-provider", base_url: "http://localhost:8124" };
      store.actions.setProviders({ providers: [{ ...provider, base_url: "http://localhost:8125" }, added] });
      flush();
      expect(actions.card(provider.id)).toMatchObject({
        baseUrl: "http://localhost:9123",
        models: "typed-model",
      });
      expect(actions.card(added.id).baseUrl).toBe(added.base_url);
      actions.patchCard(provider.id, { baseUrl: "" });
      flush();
      expect(actions.card(provider.id).baseUrl).toBe("http://localhost:8125");
    } finally {
      dispose();
    }
  });

  it("ignores an older catalog refresh after a new connection probe", async () => {
    let finish!: (provider: ProviderMeta) => void;
    const pending = new Promise<ProviderMeta>(resolve => { finish = resolve; });
    const refreshProviderModels = vi.fn().mockReturnValueOnce(pending);
    const { provider, store, actions, dispose } = setup({
      refreshProviderModels,
      testProvider: vi.fn().mockResolvedValue({ ok: true, latency_ms: 10 }),
    });
    try {
      flush();
      const first = actions.refreshModels(provider);
      expect(actions.card(provider.id).refreshing).toBe(true);
      await actions.testProvider(provider);
      const probeMessage = actions.card(provider.id).testMessage;
      expect(probeMessage).toContain("10 ms");
      const updated = { ...provider, models: [] };
      finish(updated);
      await first;
      expect(store.state.providers[0]?.models).toEqual(provider.models);
      expect(actions.card(provider.id).testMessage).toBe(probeMessage);
      refreshProviderModels.mockResolvedValueOnce(updated);
      await actions.refreshModels(provider);
      expect(store.state.providers[0]?.models).toEqual([]);
      expect(actions.card(provider.id).refreshing).toBe(false);
    } finally {
      dispose();
    }
  });

  it("keeps a tested row when a full list requested before the test answers last", async () => {
    const provider: ProviderMeta = {
      ...includedProvider(), base_url: "http://localhost:8123",
      discovery_status: "error", ready_to_assign: false,
    };
    const tested: ProviderMeta = { ...provider, discovery_status: "ok", ready_to_assign: true };
    let answerFullList!: (list: { providers: ProviderMeta[] }) => void;
    const { store, actions, dispose } = setup({
      testProvider: vi.fn().mockResolvedValue({ ok: true, latency_ms: 10 }),
      listProviders: vi.fn()
        .mockReturnValueOnce(new Promise((resolve) => { answerFullList = resolve; }))
        .mockResolvedValueOnce({ providers: [tested] }),
    }, provider);
    try {
      flush();
      const opening = actions.toggleModelList(provider);
      await actions.testProvider(provider);
      expect(store.state.providers[0]?.ready_to_assign).toBe(true);
      answerFullList({ providers: [provider] });
      await opening;
      expect(store.state.providers[0]?.ready_to_assign).toBe(true);
    } finally {
      dispose();
    }
  });

  it.each(["answer", "failure"])("drops a model refresh of the old connection and frees its card (%s)", async (outcome) => {
    let answer!: (provider: ProviderMeta) => void;
    let fail!: (err: Error) => void;
    const connection = (refreshProviderModels: LycaonClient["refreshProviderModels"]): Partial<LycaonClient> => ({
      createProvider: vi.fn(), replaceProviderCredential: vi.fn(), refreshProviderModels,
    });
    const [client, setClient] = createSignal(connection(vi.fn(
      () => new Promise<ProviderMeta>((resolve, reject) => { answer = resolve; fail = reject; }),
    )));
    const { provider, store, actions, dispose } = setup(client);
    try {
      flush();
      const refreshing = actions.refreshModels(provider);
      expect(actions.card(provider.id).refreshing).toBe(true);
      setClient(() => connection(vi.fn()));
      flush();
      expect(actions.card(provider.id).refreshing).toBe(false);

      if (outcome === "answer") answer({ ...provider, models: [providerModel("old-connection")] });
      else fail(new Error("old connection closed"));
      await refreshing;
      expect(store.state.providers[0]?.models).toEqual(provider.models);
      expect(actions.card(provider.id).testMessage).toBeUndefined();
      expect(actions.card(provider.id).refreshFailure).toBeUndefined();
    } finally {
      dispose();
    }
  });

  it("discards an in-flight connection test when the API key is replaced", async () => {
    let resolveTest!: (res: { ok: boolean; latency_ms?: number; message?: string }) => void;
    const pendingTest = new Promise<{ ok: boolean; latency_ms?: number; message?: string }>(resolve => {
      resolveTest = resolve;
    });
    const openrouter: ProviderMeta = {
      id: "openrouter",
      kind: "openrouter",
      label: "OpenRouter",
      base_url: "https://openrouter.ai/api/v1",
      configured: true,
      ready_to_assign: true,
      credential_present: true,
      credential_source: "stored",
      requires_api_key: true,
      discovery_status: "ok",
      features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
      models: [providerModel("anthropic/claude-sonnet-4")],
    };
    const { actions, dispose } = setup({
      testProvider: vi.fn().mockReturnValueOnce(pendingTest),
      replaceProviderCredential: vi.fn().mockResolvedValue(openrouter),
      listProviders: vi.fn().mockResolvedValue({ providers: [openrouter] }),
    }, openrouter);
    try {
      flush();
      const inFlight = actions.testProvider(openrouter);
      expect(actions.card(openrouter.id).testing).toBe(true);

      actions.patchCard(openrouter.id, { apiKey: "sk-or-v1-replacement" });
      await actions.saveCredential(openrouter);
      expect(actions.card(openrouter.id).testing).toBe(false);
      expect(actions.card(openrouter.id).testMessage).toBeUndefined();

      resolveTest({ ok: true, latency_ms: 25 });
      await inFlight;
      expect(actions.card(openrouter.id).testMessage).toBeUndefined();
    } finally {
      dispose();
    }
  });

  it("distinguishes create refusal from committed create with credential or reload failure on retry", async () => {
    const tmpl = {
      kind: "openai_compatible",
      label: "Custom",
      base_url: "https://api.example.com/v1",
      endpoint_style: "url",
      requires_api_key: true,
      api_key_optional: false,
      requires_deployments: false,
    };
    let formState = {
      ...emptyForm(),
      kind: "openai_compatible",
      label: "Acme",
      baseUrl: "https://api.example.com/v1",
      apiKey: "synthetic-key-1",
      requireApiKey: true,
    };
    const store = createSettingsStore({ providers: [] });
    const setShowAddForm = vi.fn();
    const setSelectedId = vi.fn();
    const createdProvider: ProviderMeta = {
      ...includedProvider(),
      id: "acme",
      kind: "openai_compatible",
      label: "Acme",
      base_url: "https://api.example.com/v1",
    };

    const createProvider = vi.fn()
      .mockRejectedValueOnce(new Error("create refused"))
      .mockResolvedValueOnce(createdProvider);
    const replaceProviderCredential = vi.fn()
      .mockRejectedValueOnce(new Error("credential store unavailable"))
      .mockResolvedValueOnce(createdProvider);
    const listProviders = vi.fn()
      .mockResolvedValueOnce({ providers: [createdProvider] })
      .mockRejectedValueOnce(new Error("reload transient failure"))
      .mockResolvedValueOnce({ providers: [createdProvider] });

    const actions = createProviderActions({
      client: () => stubClient({ createProvider, replaceProviderCredential, listProviders }),
      providers: () => store.state.providers,
      settingsStore: () => store,
      form: () => formState,
      setForm: (patch) => { formState = { ...formState, ...patch }; },
      kinds: () => [tmpl as never],
      selectedTemplate: () => tmpl as never,
      existingIds: () => new Set(store.state.providers.map((p) => p.id)),
      selectedId: () => null,
      setSelectedId,
      setShowAddForm,
      notifyAddOpenChange: vi.fn(),
      removeProviderFromSettings: vi.fn(),
    });

    // 1. Create refusal: credential save is not called.
    await actions.addProvider();
    expect(createProvider).toHaveBeenCalledTimes(1);
    expect(replaceProviderCredential).not.toHaveBeenCalled();
    expect(formState.error).toBe("create refused");

    // 2. Committed create + credential failure: refreshes catalog and sets "credential" step.
    await actions.addProvider();
    expect(createProvider).toHaveBeenCalledTimes(2);
    expect(replaceProviderCredential).toHaveBeenCalledTimes(1);
    expect(store.state.providers.map((p) => p.id)).toEqual(["acme"]);
    expect(actions.pendingAddStep()).toBe("credential");
    expect(formState.error).toBe("credential store unavailable");

    // 3. Retry after credential failure: skips createProvider, saves credential, fails reload.
    await actions.addProvider();
    expect(createProvider).toHaveBeenCalledTimes(2);
    expect(replaceProviderCredential).toHaveBeenCalledTimes(2);
    expect(actions.pendingAddStep()).toBe("reload");
    expect(formState.error).toBe("reload transient failure");

    // 4. Editing credential input on a reload-only retry is refused rather than silently discarded.
    formState = { ...formState, apiKey: "synthetic-key-edited" };
    await actions.addProvider();
    expect(createProvider).toHaveBeenCalledTimes(2);
    expect(replaceProviderCredential).toHaveBeenCalledTimes(2);
    expect(listProviders).toHaveBeenCalledTimes(2);
    expect(formState.error).toBeTruthy();

    // 5. Restoring unchanged input finishes reload without re-creating or re-writing credential.
    formState = { ...formState, apiKey: "synthetic-key-1" };
    await actions.addProvider();
    expect(createProvider).toHaveBeenCalledTimes(2);
    expect(replaceProviderCredential).toHaveBeenCalledTimes(2);
    expect(actions.pendingAddStep()).toBeNull();
    expect(setShowAddForm).toHaveBeenCalledWith(false);
    expect(setSelectedId).toHaveBeenCalledWith("acme");
    expect(formState.apiKey).toBe("");
  });

  it("blocks committed-config drift across retries and prevents client-A create from writing credentials to client-B", async () => {
    const tmpl = {
      kind: "azure_openai",
      label: "Azure",
      base_url: "https://azure.example.com",
      endpoint_style: "url",
      requires_api_key: true,
      api_key_optional: false,
      requires_deployments: true,
    };
    let formState = {
      ...emptyForm(),
      kind: "azure_openai",
      label: "Az1",
      baseUrl: "https://azure.example.com",
      models: "dep-a",
      apiKey: "synthetic-key-a",
      requireApiKey: true,
    };
    const store = createSettingsStore({ providers: [] });
    const createdProvider: ProviderMeta = {
      ...includedProvider(),
      id: "az1",
      kind: "azure_openai",
      label: "Az1",
      base_url: "https://azure.example.com",
    };

    const clientA = stubClient({
      createProvider: vi.fn().mockResolvedValue(createdProvider),
      replaceProviderCredential: vi.fn().mockRejectedValue(new Error("cred-fail-a")),
      listProviders: vi.fn().mockResolvedValue({ providers: [createdProvider] }),
    });
    const clientB = stubClient({
      createProvider: vi.fn().mockResolvedValue(createdProvider),
      replaceProviderCredential: vi.fn().mockResolvedValue(createdProvider),
      listProviders: vi.fn().mockResolvedValue({ providers: [createdProvider] }),
    });
    let activeClient: LycaonClient = clientA;

    const actions = createProviderActions({
      client: () => activeClient,
      providers: () => store.state.providers,
      settingsStore: () => store,
      form: () => formState,
      setForm: (patch) => { formState = { ...formState, ...patch }; },
      kinds: () => [tmpl as never],
      selectedTemplate: () => tmpl as never,
      existingIds: () => new Set(store.state.providers.map((p) => p.id)),
      selectedId: () => null,
      setSelectedId: vi.fn(),
      setShowAddForm: vi.fn(),
      notifyAddOpenChange: vi.fn(),
      removeProviderFromSettings: vi.fn(),
    });

    // Commit create on client A; credential fails.
    await actions.addProvider();
    expect(clientA.createProvider).toHaveBeenCalledTimes(1);
    expect(clientA.replaceProviderCredential).toHaveBeenCalledTimes(1);

    // Editing deployment/models between attempts must NOT silently succeed or call credential save.
    formState = { ...formState, models: "dep-b" };
    await actions.addProvider();
    expect(clientA.createProvider).toHaveBeenCalledTimes(1);
    expect(clientA.replaceProviderCredential).toHaveBeenCalledTimes(1);
    expect(formState.error).toBeTruthy();

    // Switching to client B invalidates client A's pendingAdd so client B must create first.
    activeClient = clientB;
    formState = { ...formState, models: "dep-a" };
    await actions.addProvider();
    expect(clientB.createProvider).toHaveBeenCalledTimes(1);
    expect(clientB.replaceProviderCredential).toHaveBeenCalledTimes(1);
  });

  it("drops stale cross-provider list snapshots and preserves primary test outcome on secondary list failure", async () => {
    const provA: ProviderMeta = {
      ...includedProvider(),
      id: "prov-a",
      base_url: "https://a.example/v1",
    };
    const provB: ProviderMeta = {
      ...includedProvider(),
      id: "prov-b",
      base_url: "https://b-old.example/v1",
    };
    const provBUpdated: ProviderMeta = {
      ...provB,
      base_url: "https://b-new.example/v1",
    };

    let resolveStaleList!: (res: { providers: ProviderMeta[] }) => void;
    const staleList = new Promise<{ providers: ProviderMeta[] }>((resolve) => {
      resolveStaleList = resolve;
    });
    const listProviders = vi.fn()
      .mockReturnValueOnce(staleList)
      .mockResolvedValueOnce({ providers: [provA, provBUpdated] })
      .mockRejectedValueOnce(new Error("secondary list failed"));

    const testClient = stubClient({
      testProvider: vi.fn().mockResolvedValue({ ok: true, latency_ms: 14 }),
      updateProvider: vi.fn().mockResolvedValue(provBUpdated),
      listProviders,
    });
    const store = createSettingsStore({ providers: [provA, provB] });
    const actions = createProviderActions({
      client: () => testClient,
      providers: () => store.state.providers,
      settingsStore: () => store,
      form: emptyForm,
      setForm: vi.fn(),
      kinds: () => [],
      selectedTemplate: () => undefined,
      existingIds: () => new Set(["prov-a", "prov-b"]),
      selectedId: () => null,
      setSelectedId: vi.fn(),
      setShowAddForm: vi.fn(),
      notifyAddOpenChange: vi.fn(),
      removeProviderFromSettings: vi.fn(),
    });
    const dispose = createRoot((d) => {
      actions.observeProviders();
      return d;
    });
    try {
      flush();
      const testA = actions.testProvider(provA);
      await Promise.resolve();

      actions.patchCard(provB.id, { baseUrl: "https://b-new.example/v1" });
      await actions.saveEndpoint(provB);
      expect(store.state.providers.find((p) => p.id === "prov-b")?.base_url).toBe(
        "https://b-new.example/v1",
      );

      // Stale list from testProvider(provA) must NOT clobber provB's newer snapshot.
      resolveStaleList({ providers: [provA, provB] });
      await testA;
      expect(store.state.providers.find((p) => p.id === "prov-b")?.base_url).toBe(
        "https://b-new.example/v1",
      );

      // Secondary listProviders failure after testProvider must not overwrite primary test outcome.
      await actions.testProvider(provA);
      expect(actions.card(provA.id).testMessage).toContain("14 ms");
      expect(actions.card(provA.id).testMessage).not.toContain("secondary list failed");
    } finally {
      dispose();
    }
  });

  it("blocks retry after credential failure when deployment priced_as changes or is removed", async () => {
    const tmpl = {
      kind: "azure_openai",
      label: "Azure",
      base_url: "https://azure.example.com",
      endpoint_style: "url",
      requires_api_key: true,
      api_key_optional: false,
      requires_deployments: true,
    };
    let formState = {
      ...emptyForm(),
      kind: "azure_openai",
      label: "AzPricing",
      baseUrl: "https://azure.example.com",
      models: "dep-a=gpt-4o",
      apiKey: "synthetic-key-a",
      requireApiKey: true,
    };
    const store = createSettingsStore({ providers: [] });
    const createdProvider: ProviderMeta = {
      ...includedProvider(),
      id: "azpricing",
      kind: "azure_openai",
      label: "AzPricing",
      base_url: "https://azure.example.com",
    };

    const createProvider = vi.fn().mockResolvedValue(createdProvider);
    const replaceProviderCredential = vi.fn()
      .mockRejectedValueOnce(new Error("cred-fail"))
      .mockResolvedValueOnce(createdProvider);
    const listProviders = vi.fn().mockResolvedValue({ providers: [createdProvider] });

    const actions = createProviderActions({
      client: () => stubClient({ createProvider, replaceProviderCredential, listProviders }),
      providers: () => store.state.providers,
      settingsStore: () => store,
      form: () => formState,
      setForm: (patch) => { formState = { ...formState, ...patch }; },
      kinds: () => [tmpl as never],
      selectedTemplate: () => tmpl as never,
      existingIds: () => new Set(store.state.providers.map((p) => p.id)),
      selectedId: () => null,
      setSelectedId: vi.fn(),
      setShowAddForm: vi.fn(),
      notifyAddOpenChange: vi.fn(),
      removeProviderFromSettings: vi.fn(),
    });

    // Commit create with dep-a=gpt-4o; credential fails.
    await actions.addProvider();
    expect(createProvider).toHaveBeenCalledTimes(1);
    expect(replaceProviderCredential).toHaveBeenCalledTimes(1);

    // Changing priced_as must be refused instead of skipping createProvider.
    formState = { ...formState, models: "dep-a=gpt-4.1", error: undefined };
    await actions.addProvider();
    expect(createProvider).toHaveBeenCalledTimes(1);
    expect(replaceProviderCredential).toHaveBeenCalledTimes(1);
    expect(formState.error).toBeTruthy();

    // Removing priced_as (missing pricing name) must also be refused.
    formState = { ...formState, models: "dep-a", error: undefined };
    await actions.addProvider();
    expect(createProvider).toHaveBeenCalledTimes(1);
    expect(replaceProviderCredential).toHaveBeenCalledTimes(1);
    expect(formState.error).toBeTruthy();

    // Restoring the exact parsed pair allows the credential retry to complete.
    formState = { ...formState, models: "dep-a=gpt-4o", error: undefined };
    await actions.addProvider();
    expect(createProvider).toHaveBeenCalledTimes(1);
    expect(replaceProviderCredential).toHaveBeenCalledTimes(2);
    expect(actions.pendingAddStep()).toBeNull();
  });

  it.each(["refresh-b-first", "status-a-first"] as const)(
    "keeps both rows current when provider A status read and provider B model refresh finish (%s)",
    async (order) => {
      const provA: ProviderMeta = {
        ...includedProvider(),
        id: "prov-a",
        base_url: "https://a.example/v1",
        discovery_status: "error",
        ready_to_assign: false,
      };
      const provATested: ProviderMeta = {
        ...provA,
        discovery_status: "ok",
        ready_to_assign: true,
      };
      const provB: ProviderMeta = {
        ...includedProvider(),
        id: "prov-b",
        base_url: "https://b.example/v1",
        models: [providerModel("old-b")],
      };
      const provBRefreshed: ProviderMeta = {
        ...provB,
        models: [providerModel("new-b-1"), providerModel("new-b-2")],
      };

      let resolveListA!: (res: { providers: ProviderMeta[] }) => void;
      const listAPromise = new Promise<{ providers: ProviderMeta[] }>((resolve) => {
        resolveListA = resolve;
      });
      let resolveRefreshB!: (res: ProviderMeta) => void;
      const refreshBPromise = new Promise<ProviderMeta>((resolve) => {
        resolveRefreshB = resolve;
      });

      const testClient = stubClient({
        testProvider: vi.fn().mockResolvedValue({ ok: true, latency_ms: 11 }),
        listProviders: vi.fn().mockReturnValueOnce(listAPromise),
        refreshProviderModels: vi.fn().mockReturnValueOnce(refreshBPromise),
      });
      const store = createSettingsStore({ providers: [provA, provB] });
      const actions = createProviderActions({
        client: () => testClient,
        providers: () => store.state.providers,
        settingsStore: () => store,
        form: emptyForm,
        setForm: vi.fn(),
        kinds: () => [],
        selectedTemplate: () => undefined,
        existingIds: () => new Set(["prov-a", "prov-b"]),
        selectedId: () => null,
        setSelectedId: vi.fn(),
        setShowAddForm: vi.fn(),
        notifyAddOpenChange: vi.fn(),
        removeProviderFromSettings: vi.fn(),
      });
      const dispose = createRoot((d) => {
        actions.observeProviders();
        return d;
      });
      try {
        flush();
        const testA = actions.testProvider(provA);
        await Promise.resolve();
        const refreshB = actions.refreshModels(provB);

        if (order === "refresh-b-first") {
          resolveRefreshB(provBRefreshed);
          await refreshB;
          resolveListA({ providers: [provATested, provB] });
          await testA;
        } else {
          resolveListA({ providers: [provATested, provB] });
          await testA;
          resolveRefreshB(provBRefreshed);
          await refreshB;
        }

        const finalA = store.state.providers.find((p) => p.id === "prov-a");
        const finalB = store.state.providers.find((p) => p.id === "prov-b");
        expect(finalA?.discovery_status).toBe("ok");
        expect(finalA?.ready_to_assign).toBe(true);
        expect(finalB?.models.map((m) => m.id)).toEqual(["new-b-1", "new-b-2"]);
      } finally {
        dispose();
      }
    },
  );

  it("refuses a blank credential retry during reload phase when a credential was already saved", async () => {
    let formState = {
      ...emptyForm(),
      kind: "openrouter",
      label: "OpenRouter",
      baseUrl: "https://openrouter.ai/api/v1",
      apiKey: "sk-committed-key",
      requireApiKey: true,
    };
    const setForm = vi.fn((patch: Partial<typeof formState>) => {
      formState = { ...formState, ...patch };
    });
    const listProviders = vi.fn()
      .mockRejectedValueOnce(new Error("temporary reload failure"))
      .mockResolvedValueOnce({ providers: [] });
    const testClient = stubClient({
      createProvider: vi.fn().mockResolvedValue({}),
      replaceProviderCredential: vi.fn().mockResolvedValue({}),
      listProviders,
    });
    const store = createSettingsStore({ providers: [] });
    const actions = createProviderActions({
      client: () => testClient,
      providers: () => store.state.providers,
      settingsStore: () => store,
      form: () => formState,
      setForm,
      kinds: () => [],
      selectedTemplate: () => ({
        kind: "openrouter",
        label: "OpenRouter",
        default_base_url: "https://openrouter.ai/api/v1",
        requires_api_key: true,
      } as never),
      existingIds: () => new Set(),
      selectedId: () => null,
      setSelectedId: vi.fn(),
      setShowAddForm: vi.fn(),
      notifyAddOpenChange: vi.fn(),
      removeProviderFromSettings: vi.fn(),
    });

    await actions.addProvider();
    expect(listProviders).toHaveBeenCalledTimes(1);

    // Clearing the API key on retry must not silently proceed when a credential was already committed.
    formState = { ...formState, apiKey: "" };
    await actions.addProvider();
    expect(listProviders).toHaveBeenCalledTimes(1);
    expect(formState.error).toContain("already saved with a credential");
  });
});
