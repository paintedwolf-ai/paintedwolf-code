import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@solidjs/testing-library";
import { createSettingsStore } from "../../../store/settings-store.ts";
import { includedProvider } from "../../../test/local-generation-fixture.ts";
import { providers as remoteProviders } from "../../../test/provider-panel-fixture.tsx";
import { ProvidersPanel } from "./ProvidersPanel.tsx";

describe("included local model settings", () => {
  it("shows the admitted context without remote setup controls", async () => {
    const provider = includedProvider();
    const store = createSettingsStore({ providers: [provider] });
    render(() => <ProvidersPanel
      client={{ listProviders: vi.fn().mockResolvedValue([provider]), listProviderKinds: vi.fn().mockResolvedValue([]) } as never}
      settingsStore={store} providers={store.state.providers} onRemoveProvider={() => undefined}
    />);
    await waitFor(() => expect(screen.getByTestId("providers-row-nativegen")).toBeTruthy());
    fireEvent.click(screen.getByTestId("providers-row-nativegen"));
    expect((await screen.findByTestId("provider-name-nativegen")).textContent).toBe("Painted Wolf Code (included)");
    expect(screen.getByTestId("provider-included-summary-nativegen").classList.contains("den-activity-span")).toBe(true);
    expect(screen.getByTestId("local-model-context").textContent).toContain((16384).toLocaleString());
    expect(screen.queryByTestId("provider-remove-nativegen")).toBeNull();
    expect(screen.queryByTestId("provider-rename-trigger")).toBeNull();
    expect(screen.queryByTestId("provider-endpoint-nativegen")).toBeNull();
    expect(screen.getByTestId("provider-secret-trust-nativegen")).toBeTruthy();
  });

  it("lets the user cancel a deferred load while keeping the selected model", async () => {
    const waiting = includedProvider({ state: "insufficient_memory", recovery_action: "none" });
    const idle = includedProvider({ state: "idle", recovery_action: "retry" });
    let current = waiting;
    const cancel = vi.fn().mockImplementation(async () => {
      current = idle;
      return idle.local_runtime;
    });
    const store = createSettingsStore({ providers: [waiting] });
    render(() => <ProvidersPanel
      client={{
        listProviders: vi.fn().mockImplementation(async () => [current]),
        listProviderKinds: vi.fn().mockResolvedValue([]),
        cancelLocalModelTransfer: cancel,
      } as never}
      settingsStore={store} providers={store.state.providers} onRemoveProvider={() => undefined}
    />);
    fireEvent.click(await screen.findByTestId("providers-row-nativegen"));
    expect(await screen.findByText("Waiting for memory")).toBeTruthy();
    expect(screen.queryByText("The last request did not finish successfully.")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Cancel load" }));
    await waitFor(() => expect(cancel).toHaveBeenCalledWith("nativegen"));
    await screen.findByRole("button", { name: "Load model" });
    expect(screen.queryByRole("button", { name: "Cancel load" })).toBeNull();
    expect(store.state.providers[0]?.local_runtime?.selected_model).toBe(waiting.local_runtime?.selected_model);
  });

  it("offers repair while unconfigured, displays the host result, and preserves remote providers", async () => {
    const damaged = includedProvider({ state: "repair_required", recovery_action: "repair" });
    const ready = includedProvider();
    const remote = remoteProviders[0]!;
    const store = createSettingsStore({ providers: [damaged, remote] });
    const repair = vi.fn().mockResolvedValue({ ok: true, status: ready.local_runtime });
    render(() => <ProvidersPanel
      client={{ listProviders: vi.fn().mockResolvedValue([ready, remote]), listProviderKinds: vi.fn().mockResolvedValue([]), repairLocalGeneration: repair } as never}
      settingsStore={store} providers={store.state.providers} onRemoveProvider={() => undefined}
    />);
    await waitFor(() => expect(screen.getByTestId("providers-row-nativegen")).toBeTruthy());
    fireEvent.click(screen.getByTestId("providers-row-nativegen"));
    const card = await screen.findByTestId("provider-card-nativegen");
    expect(within(card).getByRole("status").getAttribute("data-configured")).toBe("false");
    expect(screen.queryByTestId("provider-remove-nativegen")).toBeNull();
    expect(screen.queryByTestId("provider-endpoint-nativegen")).toBeNull();
    expect(screen.getByTestId("provider-secret-trust-nativegen")).toBeTruthy();
    fireEvent.click(await screen.findByRole("button", { name: "Repair model" }));
    await waitFor(() => expect(repair).toHaveBeenCalledWith("nativegen"));
    await waitFor(() => expect(screen.getByTestId("local-model-context").textContent).toContain((16384).toLocaleString()));
    expect(repair).toHaveBeenCalledTimes(1);
    expect(within(screen.getByTestId("provider-card-nativegen")).getByRole("status").getAttribute("data-configured")).toBe("true");
    expect(screen.queryByRole("button", { name: "Repair model" })).toBeNull();
    expect(store.state.providers.map((provider) => provider.id)).toContain(remote.id);
  });
});
