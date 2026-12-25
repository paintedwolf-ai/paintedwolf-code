import type { LycaonClient } from "../../api/client.ts";
import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { SessionDatabasesPanel } from "./SessionDatabasesPanel.tsx";
import { stubClient } from "../../test/client-fixture.ts";
import { noteHostInfo } from "../../platform/connection/host-identity.ts";
import { testHostInfo } from "../../platform/connection/host-identity-test.ts";
import { createSessionsClient } from "../../api/http-capabilities/sessions.ts";

afterEach(cleanup);

describe("worker investigations", () => {
  it.each([true, false])("keeps the exact operation across reply loss (adopt=%s)", async (adopt) => {
    Element.prototype.scrollIntoView = vi.fn();
    const [revision, update] = createSignal(0);
    const root = crypto.randomUUID();
    const parent = crypto.randomUUID();
    const project = crypto.randomUUID();
    const server = { root, generation: 3 };
    const endpoint = `/v1/sessions/${parent}/investigations`;
    const offer = {
      adopt,
      owner: "a".repeat(64),
      digest: "d".repeat(64),
      table: "tasks",
      worker: "Worker",
      partial: false,
      source_generation: adopt ? 1 : server.generation,
      destination_generation: adopt ? server.generation : 1,
    };
    const transfer = vi.fn(async (_path: string, _init?: RequestInit) => {
      throw new Error("reply lost");
    });
    const requests: string[] = [];
    const cursor = "worker+table/2=";
    const firstPage = `${endpoint}?root_id=${root}`;
    const secondPage = `${firstPage}&cursor=${encodeURIComponent(cursor)}`;
    const list = async <T,>(path: string, init?: RequestInit): Promise<T> => {
      requests.push(path);
      if ((init?.method ?? "GET") !== "GET") throw new Error("unexpected mutation");
      if (path === firstPage) {
        return { offers: [{ ...offer, table: "previous", digest: "b".repeat(64) }], next_cursor: cursor } as T;
      }
      if (path === secondPage) return { offers: [offer] } as T;
      throw new Error("unrecognized request");
    };
    const client = stubClient({
      listSessionDatabases: async () => ({ entries: [{
        root_id: server.root, name: "src.db", generation: server.generation, read_only: false,
        label: "src", bytes: 512, partial: false, last_commit: "", plans: [],
      }] }),
      listSessionInvestigations: createSessionsClient(list, { baseUrl: "", apiToken: "" }).listSessionInvestigations,
      transferSessionInvestigation: createSessionsClient(transfer, { baseUrl: "", apiToken: "" }).transferSessionInvestigation,
    });
    noteHostInfo(testHostInfo(), client);
    const [recipient, setRecipient] = createSignal<LycaonClient>(client);
    render(() => (
      <SessionDatabasesPanel client={recipient()} sessionId={parent} projectId={project} revision={String(revision())} review={false} />
    ));
    flush();
    fireEvent.click(screen.getByRole("button", { name: "Databases" }));
    fireEvent.click(await screen.findByRole("button", { name: /Review worker/ }));
    fireEvent.click(await screen.findByRole("button", { name: "Next worker tables" }));
    flush();
    const picker = await screen.findByRole("button", { name: "Worker table" });
    expect(requests).toEqual([firstPage, secondPage]);
    expect(screen.queryByRole("button", { name: "Next worker tables" })).toBeNull();
    fireEvent.click(picker);
    flush();
    fireEvent.click(screen.getByRole("option", { name: /tasks/ }));
    flush();
    const input = screen.getByRole("textbox");
    fireEvent.input(input, { target: { value: "copy_1" } });
    flush();
    fireEvent.click(screen.getByRole("button", { name: "Create table" }));
    await screen.findByRole("button", { name: /Check copy/ });
    expect(input.hasAttribute("disabled")).toBe(true);
    server.generation++;
    update(1);
    flush();
    fireEvent.click(await screen.findByRole("button", { name: /Check previous/ }));
    const calls = transfer.mock.calls;
    expect(calls).toHaveLength(2);
    for (const [path, init] of calls) {
      expect(path).toBe(endpoint);
      expect(init?.method).toBe("POST");
    }
    const body = JSON.parse(String(calls[0]?.[1]?.body));
    expect(body).toEqual({
      action: "copy",
      adopt,
      owner: offer.owner,
      digest: offer.digest,
      operation_id: expect.any(String),
      root_id: root,
      destination: "copy_1",
    });
    expect(JSON.parse(String(calls[1]?.[1]?.body))).toEqual({ ...body, action: "check" });
    server.root = crypto.randomUUID();
    update(2);
    flush();
    expect(screen.queryByRole("textbox")).toBeNull();
    await screen.findByRole("button", { name: /Review worker/ });
    expect(screen.queryByRole("button", { name: /Check previous/ })).toBeNull();
    server.root = root;
    const elsewhere = stubClient({ listSessionDatabases: client.listSessionDatabases });
    noteHostInfo(testHostInfo({ host_id: crypto.randomUUID() }), elsewhere);
    setRecipient(elsewhere);
    flush();
    await screen.findByRole("button", { name: /Review worker/ });
    expect(screen.queryByRole("button", { name: /Check previous/ })).toBeNull();
  });
});
