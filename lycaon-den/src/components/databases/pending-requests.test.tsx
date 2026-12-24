import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { createSignal, flush, Show } from "solid-js";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import type { DatabaseArchiveRequest, InvestigationTransfer, SessionDatabase } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { type ArchiveReviews, DatabaseArchiveActions } from "./DatabaseArchiveActions.tsx";
import { InvestigationActions, type InvestigationReceipts } from "./InvestigationActions.tsx";
import { PendingRequests } from "./pending-requests.ts";

const invoke = vi.fn();
vi.mock("@tauri-apps/api/core", () => ({ invoke: (...args: unknown[]) => invoke(...args) }));
vi.mock("../../platform/runtime.ts", () => ({ isTauriRuntime: () => true, tauriPlatform: () => null }));

const bytes = Object.getOwnPropertyDescriptor(Blob.prototype, "arrayBuffer");
const scroll = Object.getOwnPropertyDescriptor(Element.prototype, "scrollIntoView");
beforeEach(() => { Element.prototype.scrollIntoView = () => {}; });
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
  mount: (waits: Gate, sent: Sent[], unanswered: (request: Sent) => boolean) => { refresh: () => void };
  dismiss: string;
  open: () => Promise<void>;
  /** The operation that is started while an earlier one waits. */
  newer: string[];
  check: string;
  resumed: string;
};

const archives: Panel = {
  mount(waits, sent, unanswered) {
    Blob.prototype.arrayBuffer = () => waits.pass(() => new Uint8Array([120]).buffer);
    invoke.mockImplementation((method: string) => waits.pass(() => {
      if (method === "save_bytes" || method === "discard_save_grant") return undefined;
      return method === "read_picked_file" ? { name: "app.sqlite", bytes: [120] } : { path: "/chosen", grant: "once" };
    }));
    const client = stubClient({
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
    const pending: ArchiveReviews = new PendingRequests();
    const [row, setRow] = createSignal({ ...database });
    render(() => <Show when={row()} keyed>{(item) => (
      <DatabaseArchiveActions pending={pending} projectId="p" client={client} sessionId="s" row={item} />
    )}</Show>);
    flush();
    return { refresh: () => { setRow({ ...database }); flush(); } };
  },
  dismiss: "Dismiss review",
  async open() {
    if (!shown("Review recovery")) await press("Files and recovery");
    fireEvent.input(screen.getByRole("textbox"), { target: { value: "notes" } });
    flush();
  },
  newer: ["Review recovery", "Approve restore"],
  check: "Check transfer receipt",
  resumed: "Check transfer receipt",
};

const investigations: Panel = {
  mount(waits, sent, unanswered) {
    const client = stubClient({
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
    });
    const pending: InvestigationReceipts = new PendingRequests();
    const [row, setRow] = createSignal({ ...database });
    render(() => <Show when={row()} keyed>{(item) => (
      <InvestigationActions pending={pending} client={client} projectId="p" sessionId="s" rootId={item.root_id} name={item.name} generation={item.generation} />
    )}</Show>);
    flush();
    return { refresh: () => { setRow({ ...database }); flush(); } };
  },
  dismiss: "Dismiss",
  open: async () => {},
  newer: ["Review worker tables", "Worker table", "Create table"],
  check: "Check copy receipt",
  resumed: "Check previous receipt",
};

const operations: [string, Panel, string[], RegExp][] = [
  ["export", archives, ["Review export", "Approve export"], /sent to the chosen/],
  ["import", archives, ["Review import", "Approve import"], /Committed at/],
  ["restore", archives, archives.newer, /Committed at/],
  ["check of an import", archives, ["Review import", "Approve import", archives.check], /Committed at/],
  ["check of a restore", archives, [...archives.newer, archives.check], /Committed at/],
  ["copy", investigations, investigations.newer, /Copied at/],
  ["check of a copy", investigations, [...investigations.newer, investigations.check], /Copied at/],
];

async function perform(steps: string[], stopped = () => false) {
  for (const step of steps) {
    if (!await press(step, stopped)) return;
    if (step === "Worker table") {
      fireEvent.click(screen.getByRole("option", { name: /tasks/ }));
      flush();
    }
  }
}

// A refresh replaces the row while an operation waits, and the person starts
// another one there. However the first ends, the receipt of the second can
// still be checked.
it.each(operations)("keeps a newer operation when an earlier %s ends late", async (_name, panel, steps, done) => {
  const checks = steps.includes(panel.check);
  const whole = gate(-1);
  let applied = 0;
  panel.mount(whole, [], ({ step }) => checks && step === "apply");
  await panel.open();
  await perform(steps);
  await until(() => expect(screen.getByRole("status").textContent).toMatch(done));
  cleanup();
  expect(whole.count()).toBeGreaterThan(1);

  for (let wait = 0; wait < whole.count(); wait++) {
    for (const [ending, end] of Object.entries(endings)) {
      const at = `wait ${wait} ${ending}`;
      const waits = gate(wait);
      const sent: Sent[] = [];
      let replaced = false;
      applied = 0;
      const { refresh } = panel.mount(waits, sent, ({ step }) => step === "apply" && (replaced || checks && applied++ === 0));
      await panel.open();
      await perform(steps, waits.held);
      await until(() => expect(waits.held(), at).toBe(true));

      refresh();
      replaced = true;
      if (shown(panel.dismiss)) await press(panel.dismiss);
      await panel.open();
      await perform(panel.newer);
      await until(() => expect(shown(panel.check), at).toBe(true));
      const newer = sent.at(-1);

      // The replaced row shows nothing any more, so let everything it still does run out.
      waits.release(end);
      for (let turn = 0; turn < 10; turn++) await new Promise((resolve) => { setTimeout(resolve); });
      refresh();
      expect(shown(panel.resumed), at).toBe(true);
      await press(panel.resumed);
      expect(sent.at(-1), at).toEqual({ operation_id: newer?.operation_id, step: "check" });
      cleanup();
    }
  }
});
