import { createMemo, createRoot, flush } from "solid-js";
import { expect, it } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import { ConnectionHost } from "./connection-host.ts";

it("re-runs views that read the client before it binds", () => {
  const host = new ConnectionHost();
  const client = {} as LycaonClient;
  let runs = 0;
  const { seen, dispose } = createRoot(dispose => ({
    seen: createMemo(() => { runs++; return host.getClient(); }),
    dispose,
  }));
  try {
    expect(seen()).toBeNull();
    host.setClientForTest(client);
    flush();
    expect(seen()).toBe(client);
    host.setClientForTest(client);
    flush();
    expect(seen()).toBe(client);
    expect(runs).toBe(2);
    host.clear();
    flush();
    expect(seen()).toBeNull();
  } finally {
    dispose();
  }
});

it("binds and retires the current client before reactive observers settle", () => {
  const host = new ConnectionHost();
  const connection = { baseUrl: "http://127.0.0.1:8787", apiToken: "test" };
  const client = host.bind(connection);
  expect(client).not.toBeNull();
  expect(host.getClient()).toBe(client);
  expect(host.connection).toEqual(connection);
  expect(() => host.assertCurrent(host.generation, client)).not.toThrow();

  // Rebinding the same connection object yields a distinct client and retires the prior lifetime.
  const priorGeneration = host.generation;
  const rebound = host.bind(connection);
  expect(rebound).not.toBe(client);
  expect(host.getClient()).toBe(rebound);
  expect(host.connection).toEqual(connection);
  expect(host.connection).not.toBe(connection);
  expect(() => host.assertCurrent(priorGeneration, client)).toThrow("Backend connection changed.");
  expect(() => host.assertCurrent(host.generation, rebound)).not.toThrow();

  host.clear();
  expect(host.getClient()).toBeNull();
  expect(host.connection).toBeNull();
  expect(() => host.assertCurrent(host.generation, rebound)).toThrow("Backend connection changed.");
});

it("keeps a late handshake after clear from clearing a newer connection's handshake state", async () => {
  const host = new ConnectionHost();
  const firstClient = host.bind({ baseUrl: "http://127.0.0.1:8787", apiToken: "a" });
  let resolveFirst!: (value: Awaited<ReturnType<LycaonClient["getHost"]>>) => void;
  firstClient.getHost = () =>
    new Promise((resolve) => {
      resolveFirst = resolve;
    });
  const firstGeneration = host.generation;
  const firstHandshake = host.handshake(firstClient, firstGeneration);

  host.clear();
  const secondClient = host.bind({ baseUrl: "http://127.0.0.1:8788", apiToken: "b" });
  secondClient.getHost = () => new Promise(() => {});
  const secondGeneration = host.generation;
  void host.handshake(secondClient, secondGeneration);
  expect(host.handshakeInFlight).toBe(true);

  resolveFirst({
    host_id: "h1",
    boot_id: "b1",
    host_public_key: "pk-1",
    product_version: "1.0.0",
    contract_version: "1",
    caller: { id: "owner-1", role: "owner" },
    capabilities: [],
  });
  await expect(firstHandshake).rejects.toThrow("Backend connection changed.");
  expect(host.handshakeInFlight).toBe(true);
});
