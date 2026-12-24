import { fireEvent, render, screen, waitFor, within } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import type { ModelPolicy } from "../../api/types.ts";
import { ThinkingOverridesPanel } from "./ThinkingOverridesPanel.tsx";
import { assertNamedControl } from "../../test/controls.ts";

const ref = { provider_id: "provider", model: "model" };
const policy: ModelPolicy = { coordinator: ref, lite: ref, lists_version: "v1", agent_pool: { selection: "first", models: [] } };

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
});
