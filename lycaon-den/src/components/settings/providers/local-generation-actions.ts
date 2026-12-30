import { createStore } from "solid-js";
import type { SettingsClient } from "../../../api/http-capabilities/settings.ts";
import type { ProviderListResponse, ProviderMeta } from "../../../api/types.ts";
import { createSettingsWriter } from "../settings-write-error.ts";

type Client = Pick<SettingsClient, "repairLocalGeneration" | "loadLocalGeneration" | "listProviders">;
type Operation = { busy: boolean; error?: string };

export function createLocalGenerationActions(client: () => Client, publish: (providers: ProviderListResponse) => void) {
  const writer = createSettingsWriter({
    client,
  });
  const operations = new Map<string, Operation>();
  const [published, publishOperation] = createStore<Record<string, Operation>>({});
  const operation = (id: string) => {
    void published[id];
    return operations.get(id);
  };
  const patchOperation = (id: string, patch: Partial<Operation>) => {
    const next = { ...(operations.get(id) ?? { busy: false }), ...patch };
    // Recovery must claim the provider before another action can read it.
    operations.set(id, next);
    publishOperation(draft => { draft[id] = next; });
  };
  const recover = async (provider: ProviderMeta, action: "retry" | "repair") => {
    if (operations.get(provider.id)?.busy) return;
    patchOperation(provider.id, { busy: true, error: undefined });
    let failed = false;
    let startClient: Client | undefined;
    await writer.run({
      setting: "Local generation",
      showInline: (m) => patchOperation(provider.id, { error: m }),
      write: async ({ client: c, markAnswered }) => {
        startClient = c;
        if (action === "repair") {
          const result = await c.repairLocalGeneration(provider.id);
          if (!result.ok) {
            markAnswered();
            throw new Error(result.status.detail || "The model could not be repaired.");
          }
        } else {
          await c.loadLocalGeneration(provider.id);
        }
      },
      reload: async (_res, { client: c }) => {
        publish(await c.listProviders());
      },
      onError: () => {
        failed = true;
      },
      onFinally: () => {
        patchOperation(provider.id, { busy: false });
      },
    });
    if (failed && startClient) {
      try {
        publish(await startClient.listProviders());
      } catch {
        // Preserve the action failure when status refresh also fails.
      }
    }
  };
  return {
    recover,
    busy: (id: string) => operation(id)?.busy ?? false,
    error: (id: string) => operation(id)?.error,
  };
}
