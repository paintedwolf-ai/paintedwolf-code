import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { expect, it, vi } from "vitest";
import type { ModelPolicy } from "../../../api/types.ts";
import { createSettingsStore } from "../../../store/settings-store.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import { kinds, providers } from "../../../test/provider-panel-fixture.tsx";
import { ProvidersSettingsPanel } from "./ProvidersSettingsPanel.tsx";

const gpt = { provider_id: "openai", model: "gpt-4o" };
const llama = { provider_id: "ollama", model: "llama3.1" };
const policy: ModelPolicy = { coordinator: gpt, lite: gpt, agent_pool: { selection: "first", models: [gpt] } };

function mountPanel(updateModelPolicySettings: ReturnType<typeof vi.fn>) {
  const settingsStore = createSettingsStore({ providers, modelPolicy: policy });
  const deleteProvider = vi.fn().mockResolvedValue({ deleted: true });
  const client = stubClient({
    updateModelPolicySettings,
    deleteProvider,
    listProviders: vi.fn().mockResolvedValue({ providers: providers.slice(1) }),
    listProviderKinds: vi.fn().mockResolvedValue(kinds),
  });
  render(() => <ProvidersSettingsPanel client={client} settingsStore={settingsStore} />);
  return { settingsStore, deleteProvider };
}

function pickLlama(picker: string) {
  fireEvent.click(screen.getByTestId(picker));
  flush();
  fireEvent.click(screen.getByTestId(`${picker}-option-ollama-llama3.1`));
  flush();
}

it("saves the picked default and summarizer models and keeps the saved one when a save fails", async () => {
  const saved: ModelPolicy = { ...policy, coordinator: llama, agent_pool: { selection: "first", models: [llama] } };
  const update = vi.fn().mockResolvedValueOnce(saved).mockRejectedValueOnce(new Error("Settings are read-only"));
  const { settingsStore } = mountPanel(update);

  pickLlama("default-model-select");
  expect(update).toHaveBeenLastCalledWith({ coordinator: llama, agent_pool: { selection: "first", models: [llama] } });
  await waitFor(() => expect(screen.getByTestId("default-model-select").textContent).toContain("llama3.1"));

  const summarizer = screen.getByTestId("default-summarizer-model-select").textContent;
  pickLlama("default-summarizer-model-select");
  expect(update).toHaveBeenLastCalledWith({ lite: llama });
  await waitFor(() => expect(settingsStore.state.error).toBe("Settings are read-only"));
  await waitFor(() => expect(screen.getByTestId("default-summarizer-model-select")).toHaveProperty("disabled", false));
  expect(screen.getByTestId("default-summarizer-model-select").textContent).toBe(summarizer);
});

it("removes a provider only after its model assignments are cleared", async () => {
  const cleared: ModelPolicy = { agent_pool: { selection: "first", models: [] } };
  const update = vi.fn().mockRejectedValueOnce(new Error("Settings are read-only")).mockResolvedValueOnce(cleared);
  const { settingsStore, deleteProvider } = mountPanel(update);
  fireEvent.click(await screen.findByTestId("providers-row-openai"));
  flush();

  fireEvent.click(await screen.findByTestId("provider-remove-openai"));
  await waitFor(() => expect(settingsStore.state.error).toBe("Settings are read-only"));
  expect(deleteProvider).not.toHaveBeenCalled();
  expect(settingsStore.state.modelPolicy).toEqual(policy);

  fireEvent.click(screen.getByTestId("provider-remove-openai"));
  await waitFor(() => expect(deleteProvider).toHaveBeenCalledExactlyOnceWith("openai"));
  expect(update).toHaveBeenLastCalledWith(expect.objectContaining({ coordinator: null, lite: null }));
  await waitFor(() => expect(settingsStore.state.modelPolicy).toEqual(cleared));
});
