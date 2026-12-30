import { createStore } from "solid-js";
import type { SettingsClient } from "../../../api/http-capabilities/settings.ts";
import type { ProviderListResponse, ProviderMeta } from "../../../api/types.ts";
import { createMountedGuard, reportSettingsWriteError } from "../settings-write-error.ts";

type Client = Pick<SettingsClient, "repairLocalGeneration" | "loadLocalGeneration" | "listProviders">;
type Operation = { busy: boolean; error?: string };

export function createLocalGenerationActions(client: () => Client, publish: (providers: ProviderListResponse) => void) {
  const isMounted = createMountedGuard();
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
    const c = client();
    patchOperation(provider.id, { busy: true, error: undefined });
    try {
      let primaryError: string | undefined;
      if (action === "repair") {
        const result = await c.repairLocalGeneration(provider.id);
        if (!result.ok) {
          primaryError = result.status.detail || "The model could not be repaired.";
          reportSettingsWriteError({
            setting: "Local generation",
            message: primaryError,
            isVisible: isMounted,
            cancelled: client() !== c,
            showInline: (m) => patchOperation(provider.id, { error: m }),
          });
        }
      } else {
        await c.loadLocalGeneration(provider.id);
      }
      try {
        publish(await c.listProviders());
      } catch (refreshError) {
        if (!primaryError && isMounted()) {
          patchOperation(provider.id, {
            error: refreshError instanceof Error ? refreshError.message : String(refreshError),
          });
        }
      }
    } catch (error) {
      const msg = error instanceof Error ? error.message : String(error);
      reportSettingsWriteError({
        setting: "Local generation",
        message: msg,
        error,
        isVisible: isMounted,
        cancelled: client() !== c,
        showInline: (m) => patchOperation(provider.id, { error: m }),
      });
      try {
        publish(await c.listProviders());
      } catch {
        // Preserve the action failure when status refresh also fails.
      }
    } finally {
      patchOperation(provider.id, { busy: false });
    }
  };
  return {
    recover,
    busy: (id: string) => operation(id)?.busy ?? false,
    error: (id: string) => operation(id)?.error,
  };
}
