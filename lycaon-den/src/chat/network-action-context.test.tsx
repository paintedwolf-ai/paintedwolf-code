// @vitest-environment jsdom
import { createSignal, flush } from "solid-js";
import { fireEvent, render, waitFor } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import type { ActionDescriptor, ApprovalConfigResponse, ApprovalRule, UpdateApprovalsSettingsRequest } from "../api/types.ts";
import type { ToolPartView } from "./tool/tool-part-model.ts";
import { ActionCard } from "../components/action/ActionCard.tsx";
import { blockHostApprovalRule, NetworkActionContext } from "./network-action-context.ts";
import { stubClient } from "../test/client-fixture.ts";

function makeNetworkPart(id: string, hosts: string[]): ToolPartView {
  return {
    id,
    toolCallId: `call-${id}`,
    assistantMessageId: "a",
    messageId: "m",
    tool: "web_fetch",
    kind: "generic",
    status: "completed",
    args: {},
    output: "{}",
    externalAccess: {
      modes: ["mediated_http"],
      visibility_summary: "observed",
      endpoints: hosts.map((host) => ({
        host,
        port: 443,
        transport: "http_connect" as const,
        visibility: "observed" as const,
        decision: "allow" as const,
        attempt_count: 1,
      })),
    },
  };
}

function makeNetworkAction(hosts: string[]): ActionDescriptor {
  return {
    label: "Fetched page",
    status: "done",
    ran: { text: hosts.join(", "), noun: "url" },
    facts: [{ kind: "network", hosts, egress: "proxy_only" }],
    row: ["network"],
    links: [],
  };
}

function makeStatefulApprovalsClient(initialRules: ApprovalRule[]) {
  let storedRules = structuredClone(initialRules);
  const events: string[] = [];
  const pendingUpdates: Array<{ resolve: () => void; reject: (err: Error) => void; rules: ApprovalRule[] }> = [];

  const client = stubClient({
    getApprovalsSettings: vi.fn(async (): Promise<ApprovalConfigResponse> => {
      events.push("get");
      return {
        scope: "global",
        rules: structuredClone(storedRules),
      } as ApprovalConfigResponse;
    }),
    updateApprovalsSettings: vi.fn((req: UpdateApprovalsSettingsRequest) => {
      events.push("update:start");
      const nextRules = structuredClone(req.rules ?? []);
      return new Promise<ApprovalConfigResponse>((resolve, reject) => {
        pendingUpdates.push({
          rules: nextRules,
          resolve: () => {
            storedRules = nextRules;
            events.push("update:done");
            resolve({ scope: "global", rules: structuredClone(storedRules) } as ApprovalConfigResponse);
          },
          reject: (err: Error) => {
            events.push("update:reject");
            reject(err);
          },
        });
      });
    }),
  });

  return {
    client,
    events,
    pendingUpdates,
    storedRules: () => storedRules,
  };
}

describe("blockHostApprovalRule and BlockHosts", () => {
  it("serializes concurrent host blocks across separate mounted cards while preserving unrelated rules and deduplicating targets", async () => {
    const initial: ApprovalRule[] = [
      { category: "command", pattern: "rm -rf *", effect: "deny" },
      { category: "host", pattern: "host-a.test", effect: "ask" },
    ];
    const h = makeStatefulApprovalsClient(initial);

    const mountTranscriptCard = (id: string, hosts: string[]) => {
      const [blocked, setBlocked] = createSignal<ReadonlySet<string>>(new Set());
      const actions = {
        blockHost: async (host: string) => {
          await blockHostApprovalRule(h.client, host);
          setBlocked((prev) => new Set(prev).add(host.trim()));
        },
        isBlocked: (host: string) => blocked().has(host.trim()),
      };
      const view = render(() => (
        <NetworkActionContext value={actions}>
          <ActionCard action={makeNetworkAction(hosts)} part={makeNetworkPart(id, hosts)} />
        </NetworkActionContext>
      ));
      fireEvent.click(view.container.querySelector('[data-testid="action-card"] > button')!);
      flush();
      return view;
    };

    // Two separate mounted transcript cards sharing one backend client.
    const cardOne = mountTranscriptCard("t1", ["host-a.test", "host-b.test"]);
    const cardTwo = mountTranscriptCard("t2", ["host-c.test"]);

    const cardOneButtons = cardOne.getAllByTestId("action-block-host") as HTMLButtonElement[];
    const btnA = cardOneButtons[0]!;
    const btnB = cardOneButtons[1]!;
    const btnC = cardTwo.getByTestId("action-block-host") as HTMLButtonElement;

    fireEvent.click(btnA);
    fireEvent.click(btnB);
    fireEvent.click(btnC);
    flush();

    // Per-host blocking state keeps both host-a and host-b disabled simultaneously on cardOne.
    expect(btnA.disabled).toBe(true);
    expect(btnB.disabled).toBe(true);
    expect(btnC.disabled).toBe(true);

    // Only the first read-modify-write has started; the second waits for the first update to settle.
    await waitFor(() => expect(h.pendingUpdates).toHaveLength(1));
    expect(h.events).toEqual(["get", "update:start"]);
    h.pendingUpdates.shift()!.resolve();

    await waitFor(() => expect(h.pendingUpdates).toHaveLength(1));
    h.pendingUpdates.shift()!.resolve();

    await waitFor(() => expect(h.pendingUpdates).toHaveLength(1));
    h.pendingUpdates.shift()!.resolve();

    await waitFor(() => expect(cardOne.getAllByTestId("action-host-blocked")).toHaveLength(2));
    await waitFor(() => expect(cardTwo.getByTestId("action-host-blocked")).toBeTruthy());

    expect(h.storedRules()).toEqual([
      { category: "command", pattern: "rm -rf *", effect: "deny" },
      { category: "host", pattern: "host-a.test", effect: "deny" },
      { category: "host", pattern: "host-b.test", effect: "deny" },
      { category: "host", pattern: "host-c.test", effect: "deny" },
    ]);
  });

  it("does not mark a refused block as blocked and still allows a subsequent host block to succeed", async () => {
    const h = makeStatefulApprovalsClient([
      { category: "command", pattern: "git push", effect: "ask" },
    ]);
    const reported: unknown[] = [];
    const [blocked, setBlocked] = createSignal<ReadonlySet<string>>(new Set());
    const actions = {
      blockHost: async (host: string) => {
        try {
          await blockHostApprovalRule(h.client, host);
          setBlocked((prev) => new Set(prev).add(host.trim()));
        } catch (err) {
          reported.push(err);
        }
      },
      isBlocked: (host: string) => blocked().has(host.trim()),
    };

    const view = render(() => (
      <NetworkActionContext value={actions}>
        <ActionCard
          action={makeNetworkAction(["host-a.test", "host-b.test"])}
          part={makeNetworkPart("t3", ["host-a.test", "host-b.test"])}
        />
      </NetworkActionContext>
    ));
    fireEvent.click(view.container.querySelector('[data-testid="action-card"] > button')!);
    flush();

    const [btnA, btnB] = view.getAllByTestId("action-block-host") as HTMLButtonElement[];
    fireEvent.click(btnA!);
    fireEvent.click(btnB!);

    await waitFor(() => expect(h.pendingUpdates).toHaveLength(1));
    h.pendingUpdates.shift()!.reject(new Error("write refused"));

    await waitFor(() => expect(h.pendingUpdates).toHaveLength(1));
    h.pendingUpdates.shift()!.resolve();

    await waitFor(() => expect(reported).toHaveLength(1));
    await waitFor(() => expect(view.getAllByTestId("action-host-blocked")).toHaveLength(1));

    // host-a.test was refused: remains unblocked and re-enabled; host-b.test succeeded.
    expect(actions.isBlocked("host-a.test")).toBe(false);
    expect(actions.isBlocked("host-b.test")).toBe(true);
    const remainingButtons = view.getAllByTestId("action-block-host") as HTMLButtonElement[];
    expect(remainingButtons).toHaveLength(1);
    expect(remainingButtons[0]!.disabled).toBe(false);
    expect(h.storedRules()).toEqual([
      { category: "command", pattern: "git push", effect: "ask" },
      { category: "host", pattern: "host-b.test", effect: "deny" },
    ]);
  });

  it("scopes serialization by backend client identity", async () => {
    const clientA = makeStatefulApprovalsClient([]);
    const clientB = makeStatefulApprovalsClient([]);

    const pendingA = blockHostApprovalRule(clientA.client, "host-a.test");
    await waitFor(() => expect(clientA.pendingUpdates).toHaveLength(1));

    const pendingB = blockHostApprovalRule(clientB.client, "host-b.test");
    await waitFor(() => expect(clientB.pendingUpdates).toHaveLength(1));
    clientB.pendingUpdates.shift()!.resolve();
    await pendingB;

    expect(clientB.storedRules()).toEqual([
      { category: "host", pattern: "host-b.test", effect: "deny" },
    ]);
    expect(clientA.storedRules()).toEqual([]);

    clientA.pendingUpdates.shift()!.resolve();
    await pendingA;
    expect(clientA.storedRules()).toEqual([
      { category: "host", pattern: "host-a.test", effect: "deny" },
    ]);
  });
});
