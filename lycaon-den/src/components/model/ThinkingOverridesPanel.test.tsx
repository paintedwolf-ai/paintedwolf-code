import { fireEvent, render, screen, waitFor, within } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import type { ModelPolicy, ProviderMeta, ThinkingOverride } from "../../api/types.ts";
import { ThinkingOverridesPanel } from "./ThinkingOverridesPanel.tsx";
import { assertNamedControl } from "../../test/controls.ts";

const ref = { provider_id: "provider", model: "model" };
const policy: ModelPolicy = { coordinator: ref, lite: ref, agent_pool: { selection: "first", models: [] } };

describe("thinking section opt-in", () => {
  it("hides the whole section until enabled without writing a policy", () => {
    const change = vi.fn();
    render(() => <ThinkingOverridesPanel policy={policy} providers={[]} onChange={change} />);
    expect(screen.queryByTestId("thinking-overrides-group")).toBeNull();
    expect(screen.queryByText("model")).toBeNull();
    fireEvent.click(
      assertNamedControl(screen.getByTestId("thinking-overrides-toggle"), "checkbox"),
    );
    flush();
    expect(within(screen.getByTestId("thinking-overrides-group")).getByRole("heading")).toBeTruthy();
    expect(change).not.toHaveBeenCalled();
  });
  it("turns off every local override and hides the section", async () => {
    const [saved, setSaved] = createSignal<ModelPolicy>({ ...policy, thinking_overrides: [{ ...ref, mode: "application" }] });
    const change = vi.fn(async (thinking_overrides) => { setSaved({ ...saved(), thinking_overrides }); });
    render(() => <ThinkingOverridesPanel policy={saved()} providers={[]} project onChange={change} />);
    expect(within(screen.getByTestId("thinking-overrides-group")).getByRole("heading")).toBeTruthy();
    fireEvent.click(
      assertNamedControl(screen.getByTestId("thinking-overrides-toggle"), "checkbox"),
    );
    flush();
    await waitFor(() => expect(change).toHaveBeenCalledWith([]));
    expect(screen.queryByTestId("thinking-overrides-group")).toBeNull();
  });
  it("keeps the section open if clearing overrides fails", async () => {
    const change = vi.fn().mockRejectedValue(new Error("Could not save"));
    render(() => <ThinkingOverridesPanel policy={{ ...policy, thinking_overrides: [{ ...ref, mode: "application" }] }} providers={[]} onChange={change} />);
    fireEvent.click(
      assertNamedControl(screen.getByTestId("thinking-overrides-toggle"), "checkbox"),
    );
    flush();
    await waitFor(() => expect(screen.getByRole("alert").textContent).toBe("Could not save"));
    expect(within(screen.getByTestId("thinking-overrides-group")).getByRole("heading")).toBeTruthy();
  });
  it("keeps showing the saved token budget when a change to it is refused, and follows one that is saved", async () => {
    const provider = {
      id: "provider",
      models: [{ id: "model", thinking: { state: "supported", efforts: ["high"], budget: { min: 1024, max: 8192 } } }],
    } as unknown as ProviderMeta;
    const [saved, setSaved] = createSignal<ModelPolicy>({
      ...policy, thinking_overrides: [{ ...ref, mode: "fixed", budget_tokens: 4096 }],
    });
    const change = vi.fn(async (_overrides: ThinkingOverride[]): Promise<void> => { throw new Error("Could not save"); });
    render(() => <ThinkingOverridesPanel policy={saved()} providers={[provider]} onChange={change} />);
    const row = within(screen.getByTestId("thinking-override-row"));
    const override = row.getByRole("checkbox") as HTMLInputElement;
    const chooseHigh = () => {
      fireEvent.click(row.getByRole("button", { name: /Thinking setting/ }));
      flush();
      fireEvent.click(screen.getAllByRole("option").find((option) => option.getAttribute("data-value") === "effort:high")!);
      flush();
    };
    const savedBudgetShown = async (calls: number) => {
      await waitFor(() => {
        expect(change).toHaveBeenCalledTimes(calls);
        expect(override.disabled).toBe(false);
      });
      expect(screen.getByRole("alert").textContent).toBe("Could not save");
      expect(override.checked).toBe(true);
      expect((row.getByRole("spinbutton") as HTMLInputElement).value).toBe("4096");
    };

    fireEvent.click(override);
    flush();
    await savedBudgetShown(1);
    expect(change).toHaveBeenLastCalledWith([]);
    chooseHigh();
    await savedBudgetShown(2);

    change.mockImplementation(async (thinking_overrides) => { setSaved({ ...saved(), thinking_overrides }); });
    chooseHigh();
    await waitFor(() => expect(row.queryByRole("spinbutton")).toBeNull());
    expect(change).toHaveBeenLastCalledWith([{ ...ref, mode: "fixed", effort: "high" }]);
    fireEvent.click(override);
    flush();
    await waitFor(() => expect(override.checked).toBe(false));
    expect(change).toHaveBeenLastCalledWith([]);
  });
});
