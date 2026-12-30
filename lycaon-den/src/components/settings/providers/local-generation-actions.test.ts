import { createEffect, createRoot, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { includedProvider } from "../../../test/local-generation-fixture.ts";
import { createLocalGenerationActions } from "./local-generation-actions.ts";

describe("local model recovery", () => {
  it("admits one recovery per provider and publishes its resulting status", async () => {
    let finish!: () => void;
    const pending = new Promise<void>(resolve => { finish = resolve; });
    const provider = includedProvider();
    const client = {
      loadLocalGeneration: vi.fn().mockReturnValue(pending),
      repairLocalGeneration: vi.fn(),
      listProviders: vi.fn().mockResolvedValue({ providers: [provider] }),
    };
    const publish = vi.fn();
    const observedBusy = vi.fn();
    let actions!: ReturnType<typeof createLocalGenerationActions>;
    const dispose = createRoot(dispose => {
      actions = createLocalGenerationActions(() => client, publish);
      createEffect(() => actions.busy(provider.id), busy => { observedBusy(busy); });
      return dispose;
    });
    try {
      flush();
      const first = actions.recover(provider, "retry");
      expect(actions.busy(provider.id)).toBe(true);
      await actions.recover(provider, "repair");
      expect(client.repairLocalGeneration).not.toHaveBeenCalled();
      flush();
      expect(observedBusy.mock.calls).toEqual([[false], [true]]);
      finish();
      await first;
      expect(client.loadLocalGeneration).toHaveBeenCalledExactlyOnceWith(provider.id);
      expect(publish).toHaveBeenCalledWith({ providers: [provider] });
      expect(actions.busy(provider.id)).toBe(false);
      expect(actions.error(provider.id)).toBeUndefined();
      flush();
      expect(observedBusy.mock.calls).toEqual([[false], [true], [false]]);
    } finally {
      dispose();
    }
  });

  it("preserves failed repair details while refreshing authoritative status", async () => {
    const provider = includedProvider({ state: "repair_required", recovery_action: "repair" });
    const client = {
      loadLocalGeneration: vi.fn(),
      repairLocalGeneration: vi.fn().mockResolvedValue({ ok: false, status: { ...provider.local_runtime, detail: "Invalid bundle signature" } }),
      listProviders: vi.fn().mockResolvedValue({ providers: [provider] }),
    };
    const publish = vi.fn();
    let actions!: ReturnType<typeof createLocalGenerationActions>;
    const dispose = createRoot((d) => {
      actions = createLocalGenerationActions(() => client, publish);
      return d;
    });
    try {
      await actions.recover(provider, "repair");
      expect(actions.error(provider.id)).toBe("Invalid bundle signature");
      expect(publish).toHaveBeenCalledWith({ providers: [provider] });
      expect(actions.busy(provider.id)).toBe(false);
    } finally {
      dispose();
    }
  });

  it("keeps the operation error if refreshing status also fails and permits another attempt", async () => {
    const provider = includedProvider();
    const client = {
      loadLocalGeneration: vi.fn().mockRejectedValueOnce(new Error("Connection lost")).mockResolvedValue(undefined),
      repairLocalGeneration: vi.fn(),
      listProviders: vi.fn().mockRejectedValueOnce(new Error("Still disconnected")).mockResolvedValue({ providers: [provider] }),
    };
    const publish = vi.fn();
    let actions!: ReturnType<typeof createLocalGenerationActions>;
    const dispose = createRoot((d) => {
      actions = createLocalGenerationActions(() => client, publish);
      return d;
    });
    try {
      await actions.recover(provider, "retry");
      expect(actions.error(provider.id)).toBe("Connection lost");
      expect(actions.busy(provider.id)).toBe(false);
      expect(publish).not.toHaveBeenCalled();
      await actions.recover(provider, "retry");
      expect(actions.error(provider.id)).toBeUndefined();
      expect(publish).toHaveBeenCalledWith({ providers: [provider] });
    } finally {
      dispose();
    }
  });

  it("preserves resolved repair refusal detail when subsequent status refresh fails", async () => {
    const provider = includedProvider({ state: "repair_required", recovery_action: "repair" });
    const client = {
      loadLocalGeneration: vi.fn(),
      repairLocalGeneration: vi.fn().mockResolvedValue({
        ok: false,
        status: { ...provider.local_runtime, detail: "Invalid bundle signature" },
      }),
      listProviders: vi.fn().mockRejectedValue(new Error("status endpoint unavailable")),
    };
    const publish = vi.fn();
    let actions!: ReturnType<typeof createLocalGenerationActions>;
    const dispose = createRoot((d) => {
      actions = createLocalGenerationActions(() => client, publish);
      return d;
    });
    try {
      await actions.recover(provider, "repair");
      expect(actions.error(provider.id)).toBe("Invalid bundle signature");
      expect(actions.busy(provider.id)).toBe(false);
      expect(publish).not.toHaveBeenCalled();
    } finally {
      dispose();
    }
  });
});
