import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { ProvidersSettingsPanel } from "./ProvidersSettingsPanel.tsx";
import { createSettingsStore } from "../../../store/settings-store.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import { providerModel } from "../../../test/provider-fixtures.ts";
import { LycaonApiError } from "../../../api/http.ts";
import { API_ERROR_CODE } from "../../../api/vocab.generated.ts";
import type { ModelPolicy, ProviderMeta } from "../../../api/types.ts";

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

const initialPolicy: ModelPolicy = {
  coordinator: { provider_id: "openai", model: "gpt-4o-mini" },
  lite: { provider_id: "openai", model: "gpt-4o-mini" },
  lists_version: "v1",
  agent_pool: {
    selection: "round_robin",
    models: [{ provider_id: "openai", model: "gpt-4o-mini" }],
  },
};

describe("ProvidersSettingsPanel", () => {
  it("saves default model with lists_version and updates the store", async () => {
    const saved: ModelPolicy = {
      ...initialPolicy,
      coordinator: { provider_id: "ollama", model: "llama3.1" },
      agent_pool: {
        selection: "round_robin",
        models: [{ provider_id: "ollama", model: "llama3.1" }],
      },
      lists_version: "v2",
    };
    const settingsStore = createSettingsStore({
      providers,
      modelPolicy: { ...initialPolicy },
    });
    const updateModelPolicySettings = vi.fn().mockResolvedValue(saved);
    const client = stubClient({
      updateModelPolicySettings,
      listProviderKinds: vi.fn().mockResolvedValue([]),
    });

    render(() => (
      <ProvidersSettingsPanel client={client} settingsStore={settingsStore} />
    ));

    fireEvent.click(screen.getByTestId("default-model-select"));
    fireEvent.click(await screen.findByTestId("default-model-select-option-ollama-llama3.1"));

    await waitFor(() => expect(updateModelPolicySettings).toHaveBeenCalledWith(
      expect.objectContaining({ lists_version: "v1" }),
    ));
    expect(settingsStore.state.modelPolicy?.lists_version).toBe("v2");
  });

  it("reloads model policy when saving conflicts with newer settings", async () => {
    const fresher: ModelPolicy = {
      ...initialPolicy,
      coordinator: { provider_id: "openai", model: "gpt-4o" },
      lists_version: "v2",
    };
    const settingsStore = createSettingsStore({
      providers,
      modelPolicy: { ...initialPolicy },
    });
    const updateModelPolicySettings = vi.fn().mockRejectedValue(
      new LycaonApiError("changed", 409, API_ERROR_CODE.SETTINGS_CHANGED),
    );
    const getModelPolicySettings = vi.fn().mockResolvedValue(fresher);
    const client = stubClient({
      updateModelPolicySettings,
      getModelPolicySettings,
      listProviderKinds: vi.fn().mockResolvedValue([]),
    });

    render(() => (
      <ProvidersSettingsPanel client={client} settingsStore={settingsStore} />
    ));

    fireEvent.click(screen.getByTestId("default-model-select"));
    fireEvent.click(await screen.findByTestId("default-model-select-option-ollama-llama3.1"));

    await waitFor(() => expect(settingsStore.state.modelPolicy?.lists_version).toBe("v2"));
    expect(getModelPolicySettings).toHaveBeenCalled();
    expect(settingsStore.state.error).toBe("changed");
  });
});
