import { createRoot, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../../api/client.ts";
import type { ProviderMeta } from "../../../api/types.ts";
import { createSettingsStore } from "../../../store/settings-store.ts";
import { includedProvider } from "../../../test/local-generation-fixture.ts";
import { providerModel } from "../../../test/provider-fixtures.ts";
import { createProviderActions } from "./provider-actions.ts";
import { emptyForm } from "./provider-form-model.ts";

function setup(client: Partial<LycaonClient> = {}) {
  const provider: ProviderMeta = {
    ...includedProvider(),
    base_url: "http://localhost:8123",
    configured_models: [providerModel("initial-model")],
  };
  const store = createSettingsStore({ providers: [provider] });
  const actions = createProviderActions({
    client: () => client as LycaonClient,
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
      store.actions.setProviders([{ ...provider, base_url: "http://localhost:8125" }, added]);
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
      requires_api_key: true,
      discovery_status: "ok",
      features: { tool_calls: true, thinking: true, prompt_cache: "automatic_prefix" },
      models: [providerModel("anthropic/claude-sonnet-4")],
    };
    const store = createSettingsStore({ providers: [openrouter] });
    const actions = createProviderActions({
      client: () => ({
        testProvider: vi.fn().mockReturnValueOnce(pendingTest),
        replaceProviderCredential: vi.fn().mockResolvedValue(openrouter),
        listProviders: vi.fn().mockResolvedValue([openrouter]),
      }) as unknown as LycaonClient,
      providers: () => store.state.providers,
      settingsStore: () => store,
      form: emptyForm,
      setForm: vi.fn(),
      kinds: () => [],
      selectedTemplate: () => undefined,
      existingIds: () => new Set(["openrouter"]),
      selectedId: () => "openrouter",
      setSelectedId: vi.fn(),
      setShowAddForm: vi.fn(),
      notifyAddOpenChange: vi.fn(),
      removeProviderFromSettings: vi.fn(),
    });
    const dispose = createRoot(dispose => {
      actions.observeProviders();
      return dispose;
    });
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
});
