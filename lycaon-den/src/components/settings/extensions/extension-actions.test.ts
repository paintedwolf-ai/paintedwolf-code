import { createRoot } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createExtensionActions } from "./extension-actions.ts";
import { stubClient } from "../../../test/client-fixture.ts";

const picker = vi.hoisted(() => ({
  pickProjectFolder: vi.fn<() => Promise<string | null>>(),
}));

vi.mock("../../../platform/files/folder.ts", () => ({
  pickProjectFolder: () => picker.pickProjectFolder(),
}));

afterEach(() => {
  picker.pickProjectFolder.mockReset();
});

describe("createExtensionActions.installFromFolder", () => {
  it.each([
    ["/host/work ", "path:/host/work "],
    ["/host/my packs/cool pack", "path:/host/my packs/cool pack"],
    ["file:/host/work", "path:file:/host/work"],
    ["path:relative", "path:path:relative"],
  ])("treats picked folder %j as a literal path: source %j", async (picked, expectedSource) => {
    picker.pickProjectFolder.mockResolvedValueOnce(picked);
    const installExtensionPack = vi.fn(async () => ({ catalog: { packs: [] } }));
    const client = stubClient({ installExtensionPack });
    const publish = vi.fn();

    const { actions, dispose } = createRoot((dispose) => ({
      actions: createExtensionActions({
        client: () => client,
        captureCatalog: () => ({ publish }),
        stateRevision: () => "rev-1",
        selectedPackId: () => undefined,
        setSelectedPackId: () => undefined,
        setDetailRevision: () => undefined,
        profilePacks: () => [],
        isProject: () => false,
        unitWriteTarget: () => ({ scope: "device" }),
      }),
      dispose,
    }));

    try {
      actions.installFromFolder();
      await vi.waitFor(() => expect(installExtensionPack).toHaveBeenCalledOnce());
      expect(installExtensionPack).toHaveBeenCalledWith({
        source: expectedSource,
        expected_revision: "rev-1",
      });
    } finally {
      dispose();
    }
  });
});
