import { describe, expect, it } from "vitest";
import type { ProviderMeta } from "../../api/types.ts";
import { includedProvider } from "../../test/local-generation-fixture.ts";
import { groupProvidersByKind, isIncludedProvider, providerPickerGroup, providerStatusLabel } from "./models-editor-model.ts";
import { localGenerationView } from "./local-generation-model.ts";

describe("included model readiness", () => {
  it("keeps the bundled provider first in the local group", () => {
    const included = includedProvider();
    const withPatch = (patch: Partial<ProviderMeta>): ProviderMeta => ({ ...included, ...patch });
    expect(isIncludedProvider(included)).toBe(true);
    expect(isIncludedProvider(withPatch({ id: "custom-local", kind: "custom-local" }))).toBe(true);
    expect(isIncludedProvider(withPatch({ local_runtime: undefined }))).toBe(true);
    expect(isIncludedProvider(withPatch({ bundled_runtime: false }))).toBe(false);
    expect(isIncludedProvider(withPatch({ bundled_runtime: false, local_runtime: undefined }))).toBe(false);
    expect(isIncludedProvider(withPatch({ bundled_runtime: undefined }))).toBe(false);
    expect(isIncludedProvider(withPatch({ bundled_runtime: undefined, local_runtime: undefined }))).toBe(false);
    expect(providerPickerGroup(included)).toBe("local");
    expect(groupProvidersByKind([included])[0]?.kind).toBe("nativegen");
  });

  it("uses host recovery facts even when a catalog still claims readiness", () => {
    const included = { ...includedProvider({ state: "repair_required", recovery_action: "repair" }), ready_to_assign: true };
    expect(localGenerationView(included)).toMatchObject({ ready: false, action: "repair", actionLabel: "Repair model" });
    expect(providerStatusLabel(included)).toBe("Repair needed");
  });

  it("directs an unseeded damaged model to download or import", () => {
    const included = includedProvider({state: "repair_required", recovery_action: "retry", seed_available: false});
    expect(localGenerationView(included)).toMatchObject({action: "none", detail: "Download the model again or import a signed offline bundle."});
  });

  it("does not infer recovery from diagnostic prose", () => {
    const included = includedProvider({ state: "unavailable", recovery_action: "retry", detail: "repair required; reinstall" });
    expect(localGenerationView(included)).toMatchObject({ action: "retry", reinstall: false });
    expect(localGenerationView({})).toMatchObject({ ready: false, action: "none" });
  });

  it("displays an accepted deferred load as waiting without another retry button", () => {
    const provider = includedProvider({ state: "insufficient_memory", recovery_action: "none" });
    expect(localGenerationView(provider)).toMatchObject({
      label: "Waiting for memory",
      waitingForMemory: true,
      action: "none",
      busy: false,
    });
  });

  it("distinguishes loading, memory admission and reinstall", () => {
    expect(localGenerationView(includedProvider({ state: "loading", recovery_action: "none" })).busy).toBe(true);
    expect(providerStatusLabel(includedProvider({ state: "insufficient_memory", recovery_action: "retry" }))).toBe("Not enough memory");
    expect(localGenerationView(includedProvider({ state: "unavailable", recovery_action: "reinstall" })).reinstall).toBe(true);
  });

  it("renders an explicit unknown presentation for an unrecognized runtime state", () => {
    expect(localGenerationView(includedProvider({ state: "future_state" as never, recovery_action: "none" }))).toMatchObject({
      label: "Unknown",
      ready: false,
      busy: false,
    });
  });
});
