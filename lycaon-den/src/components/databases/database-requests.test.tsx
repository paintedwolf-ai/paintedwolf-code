import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { createSignal, flush, Show } from "solid-js";
import type { JSX } from "@solidjs/web";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { DatabaseArchiveRequest, InvestigationTransfer, SessionDatabase } from "../../api/types.ts";
import { noteHostInfo } from "../../platform/connection/host-identity.ts";
import { testHostInfo } from "../../platform/connection/host-identity-test.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { DatabaseArchiveActions } from "./DatabaseArchiveActions.tsx";
import { InvestigationActions } from "./InvestigationActions.tsx";
import { PendingRequests, requestKey, type PendingRequest } from "./pending-requests.ts";

let native = true;
const invoke = vi.fn();
vi.mock("@tauri-apps/api/core", () => ({ invoke: (...args: unknown[]) => invoke(...args) }));
vi.mock("../../platform/runtime.ts", () => ({ isTauriRuntime: () => native, tauriPlatform: () => null }));

const bytes = Object.getOwnPropertyDescriptor(Blob.prototype, "arrayBuffer");
const scroll = Object.getOwnPropertyDescriptor(Element.prototype, "scrollIntoView");
beforeEach(() => {
  Element.prototype.scrollIntoView = () => {};
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  URL.createObjectURL = () => "blob:export";
  URL.revokeObjectURL = () => {};
});
afterEach(() => {
  cleanup();
  for (const [prototype, name, own] of [[Blob.prototype, "arrayBuffer", bytes], [Element.prototype, "scrollIntoView", scroll]] as const) {
    if (own) Object.defineProperty(prototype, name, own);
    else Reflect.deleteProperty(prototype, name);
  }
});
const until = (check: () => void) => vi.waitFor(check, { interval: 1 });

const digest = "d".repeat(64);
const database: SessionDatabase = {
  root_id: crypto.randomUUID(), name: "app.db", label: "app", read_only: false,
  bytes: 1024, generation: 3, last_commit: "", partial: false, plans: [],
};

/** What the stubs do at the place where the first operation is held. */
const endings = {
  answered: () => {},
  refused: () => { throw new LycaonApiError("", 409, "idempotency_conflict"); },
  lost: () => { throw new Error("reply lost"); },
};

/**
 * Every wait of an operation passes here. The one numbered `stopAt` stays until
 * released, and any wait after it goes straight through.
 */
function gate(stopAt: number) {
  let count = 0;
  let held = false;
  let release!: (end: () => void) => void;
  const released = new Promise<() => void>((resolve) => { release = resolve; });
  return {
    held: () => held,
    count: () => count,
    release: (end: () => void) => release(end),
    async pass<T>(answer: () => T): Promise<T> {
      if (count++ === stopAt) {
        held = true;
        (await released)();
      }
      return answer();
    },
  };
}
type Gate = ReturnType<typeof gate>;

/** Clicks a button once it can be used. Answers false if the operation is held before. */
async function press(name: string, stopped = () => false): Promise<boolean> {
  await until(() => {
    if (!stopped() && screen.getByRole("button", { name }).hasAttribute("disabled")) throw new Error(`${name} is disabled`);
  });
  if (stopped()) return false;
  fireEvent.click(screen.getByRole("button", { name }));
  flush();
  return true;
}
const shown = (name: string) => screen.queryByRole("button", { name }) !== null;

type Sent = { operation_id: string; step: string };
type Panel = {
  client: (waits: Gate, sent: Sent[], unanswered: (request: Sent) => boolean) => LycaonClient;
  row: (client: LycaonClient, key: string, row: SessionDatabase) => JSX.Element;
  open: () => Promise<void>;
  /** Clears what the row shows of an earlier request, as a person would. */
  clear: () => Promise<void>;
  /** A request that commits, started while an earlier one waits. */
  newer: string[];
  check: string;
  resumed: string;
};

const archives: Panel = {
  client(waits, sent, unanswered) {
    Blob.prototype.arrayBuffer = () => waits.pass(() => new Uint8Array([120]).buffer);
    invoke.mockImplementation((method: string) => waits.pass(() => {
      if (method === "save_bytes" || method === "discard_save_grant") return undefined;
      return method === "read_picked_file" ? { name: "app.sqlite", bytes: [120] } : { path: "/chosen", grant: "once" };
    }));
    return stubClient({
      reviewSessionDatabaseArchive: (_session: string, request: DatabaseArchiveRequest) => {
        const call = { operation_id: request.operation_id, step: request.mode };
        const lost = unanswered(call);
        sent.push(call);
        return waits.pass(() => {
          if (lost) throw new Error("reply lost");
          return {
            generation: request.mode === "inspect" ? 3 : 4, source_generation: 2, digest, tables: ["notes"], sources: ["app.db · files"],
            partial: false, replaced_rows: 1, image: request.mode === "apply" && request.action === "export" ? "AAH/" : "",
          };
        });
      },
    });
  },
  row: (client, key, row) => <DatabaseArchiveActions requestKey={key} client={client} sessionId="s" row={row} />,
  async open() {
    if (!shown("Review recovery")) await press("Files and recovery");
    fireEvent.input(screen.getByRole("textbox"), { target: { value: "notes" } });
    flush();
  },
  async clear() {
    if (shown("Dismiss review")) await press("Dismiss review");
    else if (shown("Review recovery")) await press("Files and recovery");
  },
  newer: ["Review recovery", "Approve restore"],
  check: "Check transfer receipt",
  resumed: "Check transfer receipt",
};

const copies: Panel = {
  client: (waits, sent, unanswered) => stubClient({
    listSessionInvestigations: () => waits.pass(() => ({ offers: [{
      adopt: true, owner: "a".repeat(64), digest, table: "tasks", worker: "Worker", partial: false,
      source_generation: 1, destination_generation: 3,
    }], coverage: { gaps: [] } })),
    transferSessionInvestigation: (_session: string, request: InvestigationTransfer) => {
      const call = { operation_id: request.operation_id, step: request.action === "copy" ? "apply" : request.action };
      const lost = unanswered(call);
      sent.push(call);
      return waits.pass(() => {
        if (lost) throw new Error("reply lost");
        return { generation: 4, partial: false };
      });
    },
  }),
  row: (client, key, row) => (
    <InvestigationActions requestKey={key} client={client} sessionId="s" rootId={row.root_id} name={row.name} generation={row.generation} />
  ),
  open: async () => {},
  clear: async () => { if (shown("Dismiss")) await press("Dismiss"); },
  newer: ["Review worker tables", "Worker table", "Create table"],
  check: "Check copy receipt",
  resumed: "Check previous receipt",
};

/** Shows one database of a new project, so that nothing earlier is kept for it. */
function mount(panel: Panel, waits: Gate, sent: Sent[], unanswered: (request: Sent) => boolean) {
  const project = crypto.randomUUID();
  const connect = () => {
    const client = panel.client(waits, sent, unanswered);
    noteHostInfo(testHostInfo(), client);
    return { client, key: requestKey(client, project, "s", database.root_id)! };
  };
  const [view, setView] = createSignal({ ...connect(), row: { ...database } });
  render(() => <Show when={view()} keyed>{({ client, key, row }) => panel.row(client, key, row)}</Show>);
  flush();
  return {
    refresh: () => { setView((current) => ({ ...current, row: { ...database } })); flush(); },
    reconnect: () => { setView({ ...connect(), row: { ...database } }); flush(); },
  };
}

const operations: [string, Panel, string[], RegExp, boolean][] = [
  ["export", archives, ["Review export", "Approve export"], /sent to the chosen/, true],
  ["export in a browser", archives, ["Review export", "Approve export"], /sent to the chosen/, false],
  ["import", archives, ["Review import", "Approve import"], /Committed at/, true],
  ["import in a browser", archives, ["Review import", "Approve import"], /Committed at/, false],
  ["restore", archives, archives.newer, /Committed at/, true],
  ["check of an import", archives, ["Review import", "Approve import", archives.check], /Committed at/, true],
  ["check of a restore", archives, [...archives.newer, archives.check], /Committed at/, true],
  ["copy", copies, copies.newer, /Copied at/, true],
  ["check of a copy", copies, [...copies.newer, copies.check], /Copied at/, true],
];

async function perform(steps: string[], stopped = () => false) {
  for (const step of steps) {
    if (!await press(step, stopped)) return;
    if (step === "Worker table") {
      fireEvent.click(screen.getByRole("option", { name: /tasks/ }));
      flush();
    }
    if (step === "Review import" && !native) {
      const file = new File(["x"], "export.sqlite");
      fireEvent.change(screen.getByLabelText("Review SQLite import"), { target: { files: [file] } });
    }
  }
}

const status = () => screen.getByRole("status").textContent;
const askedFor = (sent: Sent[]) => sent.at(-1);

// The row is replaced at every wait, by a refresh or by a reconnect to the
// same host, and the answer then comes, is refused or is lost. Whichever row
// is there says how an approved request ended, and an earlier request never
// takes the receipt of a newer one away.
describe.each(["refresh", "reconnect"] as const)("after a %s", (interruption) => {
  it.each(operations)("an interrupted %s is accounted for", async (_name, panel, steps, done, onDesktop) => {
    native = onDesktop;
    const started = vi.spyOn(PendingRequests.prototype, "start");
    const checks = steps.includes(panel.check);
    const whole = gate(-1);
    let applied = 0;
    const lostFirst = ({ step }: Sent) => checks && step === "apply" && applied++ === 0;
    mount(panel, whole, [], lostFirst);
    await panel.open();
    await perform(steps);
    await until(() => expect(status()).toMatch(done));
    cleanup();
    expect(whole.count()).toBeGreaterThan(1);

    for (let wait = 0; wait < whole.count(); wait++) {
      for (const [ending, end] of Object.entries(endings)) {
        const at = `wait ${wait} ${ending}`;
        const waits = gate(wait);
        const sent: Sent[] = [];
        let newer = false;
        applied = 0;
        started.mockClear();
        const view = mount(panel, waits, sent, (request) => newer ? request.step === "apply" : lostFirst(request));
        await panel.open();
        await perform(steps, waits.held);
        await until(() => expect(waits.held(), at).toBe(true));
        const first = started.mock.results[0]?.value as PendingRequest<unknown> | undefined;
        const sender = first?.value.sender;
        const approved = ["exporting", "committing", "checking"].includes(first?.value.state ?? "");
        const unanswered = ending !== "answered" || checks && askedFor(sent)?.step === "apply";
        const settled = () => until(() => expect(first?.waitsFor(sender!) ?? false, at).toBe(false));
        view[interruption]();

        if (first && approved && interruption === "refresh") {
          // It says what runs, not that an answer is missing.
          const { running } = first.value;
          expect(running, at).toBeTruthy();
          expect(screen.getByRole("button", { name: running! }).hasAttribute("disabled"), at).toBe(true);
          expect(shown(panel.resumed), at).toBe(false);
          waits.release(end);
          await settled();
          if (!unanswered) {
            await until(() => expect(status(), at).toMatch(done));
          } else if (ending === "refused" && askedFor(sent)?.step !== "inspect" && first.value.state === "ended") {
            // The host settled that nothing was saved, so there is no receipt to ask for.
            await until(() => expect(status(), at).not.toBe(""));
            expect(status(), at).not.toMatch(done);
            expect(shown(panel.resumed), at).toBe(false);
          } else {
            await until(() => expect(status(), at).toMatch(/not confirmed|unconfirmed/));
            await press(first.open ? panel.resumed : steps.at(-1)!);
            if (first.open) expect(askedFor(sent), at).toEqual({ operation_id: sent[0]!.operation_id, step: "check" });
          }
        } else if (first?.open) {
          // An open request stays across reconnects and cannot be dismissed;
          // the new client checks its receipt directly.
          expect(shown("Dismiss"), at).toBe(false);
          expect(shown("Dismiss review"), at).toBe(false);
          waits.release(end);
          await settled();
          if (first.open) {
            await press(panel.resumed);
            expect(askedFor(sent), at).toEqual({ operation_id: sent[0]!.operation_id, step: "check" });
          }
        } else {
          newer = true;
          await panel.clear();
          await panel.open();
          await perform(panel.newer);
          await until(() => expect(shown(panel.check), at).toBe(true));
          const latest = askedFor(sent);
          expect(latest, at).toMatchObject({ step: "apply" });
          waits.release(end);
          await settled();
          view.refresh();
          await press(panel.resumed);
          expect(askedFor(sent), at).toEqual({ operation_id: latest!.operation_id, step: "check" });
        }
        cleanup();
      }
    }
  });
});
