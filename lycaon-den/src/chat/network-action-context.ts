import { createContext, useContext } from "solid-js";
import type { LycaonClient } from "../api/client.ts";
import { APPROVAL_CATEGORY } from "../api/vocab.generated.ts";

/** ChatView provides host actions to nested network cards through context. */
export type NetworkActions = {
  /** Block a host going forward by writing a global `host` deny rule. */
  blockHost: (host: string) => Promise<void>;
  /** Whether this host has been blocked in this session (optimistic, for immediate feedback). */
  isBlocked: (host: string) => boolean;
};

const hostBlockQueues = new WeakMap<LycaonClient, Promise<void>>();

/** Serializes global host-deny read-modify-write updates per backend client identity. */
export function blockHostApprovalRule(
  client: LycaonClient,
  host: string,
): Promise<void> {
  const target = host.trim();
  if (!target) return Promise.resolve();
  const previous = hostBlockQueues.get(client) ?? Promise.resolve();
  const run = previous.catch(() => undefined).then(async () => {
    const current = await client.getApprovalsSettings();
    const rules = [
      ...current.rules.filter(
        (rule) => !(rule.category === APPROVAL_CATEGORY.HOST && rule.pattern === target),
      ),
      {
        category: APPROVAL_CATEGORY.HOST,
        pattern: target,
        effect: "deny" as const,
      },
    ];
    await client.updateApprovalsSettings({ rules });
  });
  hostBlockQueues.set(client, run.catch(() => undefined));
  return run;
}

export const NetworkActionContext = createContext<NetworkActions | null>(null);

export const useNetworkActions = () => useContext(NetworkActionContext) ?? undefined;
