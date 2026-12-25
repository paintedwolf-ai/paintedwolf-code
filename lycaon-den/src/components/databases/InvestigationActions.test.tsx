import type { LycaonClient } from "../../api/client.ts";
import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { SessionDatabasesPanel } from "./SessionDatabasesPanel.tsx";
import { stubClient } from "../../test/client-fixture.ts";
import { noteHostInfo } from "../../platform/connection/host-identity.ts";
import { testHostInfo } from "../../platform/connection/host-identity-test.ts";
import { createSessionsClient } from "../../api/http-capabilities/sessions.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { InvestigationTransfer } from "../../api/types.ts";
import { InvestigationActions } from "./InvestigationActions.tsx";
import { PendingRequests, requestKey } from "./pending-requests.ts";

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
        return { offers: [{ ...offer, table: "previous", digest: "b".repeat(64) }], coverage: { gaps: [] }, next_cursor: cursor } as T;
      }
      if (path === secondPage) return { offers: [offer], coverage: { gaps: [] } } as T;
      throw new Error("unrecognized request");
    };
    const client = stubClient({
      listSessionDatabases: async () => ({ entries: [{
        root_id: server.root, name: "src.db", generation: server.generation, read_only: false,
        label: "src", bytes: 512, partial: false, last_commit: "", plans: [],
      }], coverage: { gaps: [] } }),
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

  // Every way the host can answer a copy, and whether a later check may
  // still find it saved.
  const answers = [
    { answer: "a refused field", error: new LycaonApiError("", 400, "invalid_request", { details: { field: "destination" } }), settled: true, checkSettled: true },
    { answer: "a reused operation", error: new LycaonApiError("", 409, "idempotency_conflict"), settled: true, checkSettled: true },
    { answer: "a busy database", error: new LycaonApiError("The host's reason.", 409, "database_busy"), settled: true, checkSettled: false },
    { answer: "an unreadable database", error: new LycaonApiError("The host's reason.", 503, "database_unreadable"), settled: true, checkSettled: false },
    { answer: "changed access", error: new LycaonApiError("The host's reason.", 409, "database_access_changed"), settled: true, checkSettled: false },
    { answer: "an unconfirmed commit", error: new LycaonApiError("The host's reason.", 409, "database_commit_unconfirmed"), settled: false, checkSettled: false },
    { answer: "a host fault", error: new LycaonApiError("", 500, "internal_error"), settled: false, checkSettled: false },
    { answer: "no reply", error: new Error("reply lost"), settled: false, checkSettled: false },
  ];

  function mount(transfer: (request: InvestigationTransfer) => Promise<{ generation: number; partial: boolean }>) {
    Element.prototype.scrollIntoView = vi.fn();
    const started = vi.spyOn(PendingRequests.prototype, "start");
    const client = stubClient({
      listSessionInvestigations: async () => ({ offers: [{
        adopt: true, owner: "a".repeat(64), digest: "d".repeat(64), table: "tasks", worker: "Worker", partial: false,
        source_generation: 1, destination_generation: 3,
      }], coverage: { gaps: [] } }),
      transferSessionInvestigation: async (_session: string, request: InvestigationTransfer) => transfer(request),
    });
    noteHostInfo(testHostInfo(), client);
    const key = requestKey(client, crypto.randomUUID(), "s", "r")!;
    render(() => <InvestigationActions requestKey={key} client={client} sessionId="s" rootId="r" name="src.db" generation={3} />);
    flush();
    return () => started.mock.results.at(-1)?.value?.open === true;
  }

  async function copy() {
    fireEvent.click(screen.getByRole("button", { name: "Review worker tables" }));
    fireEvent.click(await screen.findByRole("button", { name: "Worker table" }));
    flush();
    fireEvent.click(screen.getByRole("option", { name: /tasks/ }));
    flush();
    fireEvent.click(screen.getByRole("button", { name: "Create table" }));
  }

  it.each(answers)("after $answer to a copy, keeps the choice exactly when nothing was saved", async ({ error, settled }) => {
    const sent: InvestigationTransfer[] = [];
    const kept = mount(async (request) => { sent.push(request); throw error; });
    await copy();
    await vi.waitFor(() => expect(screen.getByRole("status").textContent).not.toBe(""));
    if (error instanceof LycaonApiError && error.message) expect(screen.getByRole("status").textContent).toContain(error.message);
    expect(kept()).toBe(!settled);
    expect(screen.getByRole("textbox").hasAttribute("disabled")).toBe(!settled);
    fireEvent.click(screen.getByRole("button", { name: settled ? "Create table" : "Check copy receipt" }));
    await vi.waitFor(() => expect(sent).toHaveLength(2));
    expect(sent[1]?.action).toBe(settled ? "copy" : "check");
    expect(sent[1]?.operation_id === sent[0]?.operation_id).toBe(!settled);
  });

  it.each(answers)("after $answer to a receipt check, forgets the copy only when it is settled", async ({ error, checkSettled }) => {
    let calls = 0;
    const kept = mount(async () => { throw calls++ ? error : new Error("reply lost"); });
    await copy();
    const check = await screen.findByRole("button", { name: "Check copy receipt" });
    await vi.waitFor(() => expect(check.hasAttribute("disabled")).toBe(false));
    fireEvent.click(check);
    await vi.waitFor(() => expect(calls).toBe(2));
    await vi.waitFor(() => expect(screen.getByRole("textbox").hasAttribute("disabled")).toBe(!checkSettled));
    expect(kept()).toBe(!checkSettled);
  });

  it("closing the form keeps an open copy and settles it when the worker is gone", async () => {
    let calls = 0;
    const kept = mount(async () => {
      if (calls++ === 0) throw new Error("reply lost");
      throw new LycaonApiError("", 400, "invalid_request", { details: { field: "owner" } });
    });
    await copy();
    const cancel = await screen.findByRole("button", { name: "Cancel" });
    await vi.waitFor(() => expect(cancel.hasAttribute("disabled")).toBe(false));
    fireEvent.click(cancel);
    flush();
    expect(kept()).toBe(true);
    expect(screen.queryByRole("textbox")).toBeNull();
    expect(screen.queryByRole("button", { name: "Dismiss" })).toBeNull();
    const check = await screen.findByRole("button", { name: "Check previous receipt" });
    fireEvent.click(check);
    await vi.waitFor(() => expect(kept()).toBe(false));
    expect(screen.getByRole("status").textContent).toContain("worker's database is no longer available");
  });
});
