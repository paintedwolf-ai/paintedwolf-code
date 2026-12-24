import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { createSignal, flush, Show } from "solid-js";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import type { DatabaseArchiveRequest, HostInfo, InvestigationTransfer, SessionDatabase } from "../../api/types.ts";
import { noteHostInfo, resetHostIdentityForTest } from "../../platform/connection/host-identity.ts";
import { testHostInfo } from "../../platform/connection/host-identity-test.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import type { LifecycleHooks } from "../commands/project-files-lifecycle.ts";
import { createSourceHistoryCommands } from "../history/project-files-history.ts";
import { briefingSelectionForBuffer } from "./file-briefing-target.ts";
import { FilesNavigationPane } from "./FilesNavigationPane.tsx";

vi.mock("../tree/FilesTree.tsx", () => ({ FilesTree: () => null }));

const scroll = Object.getOwnPropertyDescriptor(Element.prototype, "scrollIntoView");
beforeEach(() => { Element.prototype.scrollIntoView = () => {}; });
afterEach(() => {
  cleanup();
  resetHostIdentityForTest();
  if (scroll) Object.defineProperty(Element.prototype, "scrollIntoView", scroll);
  else Reflect.deleteProperty(Element.prototype, "scrollIntoView");
});

const digest = "d".repeat(64);
const database: SessionDatabase = {
  root_id: "r1", name: "app.db", label: "app", read_only: false,
  bytes: 1024, generation: 3, last_commit: "", partial: false, plans: [],
};

function mount() {
  const sent: { session: string; operation: string; step: string }[] = [];
  let answers = false;
  const reply = async <T,>(step: string, answer: T) => {
    if (step !== "inspect" && !answers) throw new Error("reply lost");
    return answer;
  };
  /** A new client, as every connection makes one, and the host that answers it. */
  const connect = (host: Partial<HostInfo> = {}): LycaonClient => {
    const client = stubClient({
      listProjectSourcePins: async () => ({ pins: [] }),
      listSourceOperations: async () => ({ operations: [] }),
      listSessionDatabases: async () => ({ entries: [{ ...database }], coverage: { gaps: [] } }),
      listSessionInvestigations: async () => ({ offers: [{
        adopt: true, owner: "a".repeat(64), digest, table: "tasks", worker: "Worker", partial: false,
        source_generation: 1, destination_generation: 3,
      }], coverage: { gaps: [] } }),
      reviewSessionDatabaseArchive: (session: string, request: DatabaseArchiveRequest) => {
        sent.push({ session, operation: request.operation_id, step: request.mode });
        return reply(request.mode, {
          generation: request.mode === "inspect" ? 3 : 4, source_generation: 2, digest, tables: ["notes"],
          sources: ["app.db · files"], partial: false, replaced_rows: 1, image: "",
        });
      },
      transferSessionInvestigation: (session: string, request: InvestigationTransfer) => {
        sent.push({ session, operation: request.operation_id, step: request.action });
        return reply(request.action, { generation: 4, partial: false });
      },
    });
    noteHostInfo(testHostInfo(host), client);
    return client;
  };
  const project = crypto.randomUUID();
  const appStore = createAppStore();
  const lifecycleHooks = (): LifecycleHooks => ({
    guardDirtyUnderPath: async () => "cancel", confirmChange: () => {}, rootLabelFor: (id) => id,
  });
  const history = createSourceHistoryCommands({
    client: () => null, projectId: () => project, sourceSessionId: () => undefined, lifecycleHooks,
  });
  const [hidden, setHidden] = createSignal(false);
  const [chat, setChat] = createSignal("chat");
  const [client, setClient] = createSignal(connect());
  const [shown, setShown] = createSignal(true);
  render(() => <Show when={shown()}>
    <FilesNavigationPane
      projectId={project} workspaceId="w1" appStore={appStore} client={client()} chatId={chat()}
      paneMode="files" hidden={hidden()} style={undefined} roots={[]}
      history={history} lifecycleHooks={lifecycleHooks} walkInitialFile={null}
      summarySelection={briefingSelectionForBuffer(null, null, undefined)}
      onOpenSummaryLocation={() => {}} onOpenReviewFile={() => {}} onOpenFile={() => {}} onSelectEntry={() => {}}
      navigationRevision={1} publishedTreeFile={null} displayedTreeFile={null} explicitTreeReveal={null}
      scopeMarksVersion={0} selectedEntry={null} createEntry={async () => "x"}
    />
  </Show>);
  flush();
  const set = (change: () => void) => { change(); flush(); };
  return {
    sent, answer: () => { answers = true; },
    hide: (value: boolean) => set(() => setHidden(value)),
    leave: (value: boolean) => set(() => setShown(!value)),
    chat: (id: string) => set(() => setChat(id)),
    connect: (host?: Partial<HostInfo>) => { const next = connect(host); set(() => setClient(() => next)); },
  };
}

async function press(name: string) {
  await vi.waitFor(() => {
    if (screen.getByRole("button", { name }).hasAttribute("disabled")) throw new Error(`${name} is disabled`);
  });
  fireEvent.click(screen.getByRole("button", { name }));
  flush();
}

async function openDatabases() {
  if (screen.getByRole("button", { name: "Databases" }).getAttribute("aria-expanded") !== "true") await press("Databases");
  await screen.findByRole("button", { name: "Files and recovery" });
}

const submitted = {
  import: {
    async submit() {
      await press("Files and recovery");
      const file = new File(["x"], "export.sqlite");
      Object.defineProperty(file, "arrayBuffer", { value: async () => new Uint8Array([120]).buffer });
      fireEvent.change(screen.getByLabelText("Review SQLite import"), { target: { files: [file] } });
      await press("Approve import");
    },
    lost: "Check transfer receipt", check: "Check transfer receipt", done: /^Committed at generation 4/,
  },
  recovery: {
    async submit() {
      await press("Files and recovery");
      await press("Review recovery");
      await press("Approve restore");
    },
    lost: "Check transfer receipt", check: "Check transfer receipt", done: /^Committed at generation 4/,
  },
  copy: {
    async submit() {
      await press("Review worker tables");
      await press("Worker table");
      fireEvent.click(screen.getByRole("option", { name: /tasks/ }));
      flush();
      await press("Create table");
    },
    lost: "Check copy receipt", check: "Check previous receipt", done: /^Copied at generation 4/,
  },
};

type View = ReturnType<typeof mount>;
const rebuilt: Record<string, (view: View) => void> = {
  "hiding the tree": (view) => { view.hide(true); view.hide(false); },
  "leaving Files": (view) => { view.leave(true); view.leave(false); },
  "another chat": (view) => { view.chat("other"); view.chat("chat"); },
  "a restarted engine": (view) => { view.connect(); },
  "another host in between": (view) => { view.connect({ host_id: crypto.randomUUID() }); view.connect(); },
};
const strangers: Record<string, (view: View) => void> = {
  "another chat": (view) => { view.chat("other"); },
  "another host": (view) => { view.connect({ host_id: crypto.randomUUID() }); },
  "another person": (view) => { view.connect({ caller: { ...testHostInfo().caller, id: crypto.randomUUID() } }); },
};

async function submitAndLose(operation: typeof submitted[keyof typeof submitted]) {
  const view = mount();
  await openDatabases();
  await operation.submit();
  await vi.waitFor(() => expect(screen.getByRole("button", { name: operation.lost }).hasAttribute("disabled")).toBe(false));
  return view;
}

it.each(Object.values(submitted).flatMap((operation, index) =>
  Object.entries(rebuilt).map(([change, rebuild]) => ({ name: Object.keys(submitted)[index], operation, change, rebuild })),
))("still asks what became of an unconfirmed $name after $change", async ({ operation, rebuild }) => {
  const view = await submitAndLose(operation);
  const commit = view.sent.at(-1);
  rebuild(view);
  await openDatabases();
  view.answer();
  await press(operation.check);
  expect(view.sent.at(-1)).toEqual({ ...commit, step: "check" });
  await vi.waitFor(() => expect(screen.getAllByRole("status").some((node) => operation.done.test(node.textContent))).toBe(true));
});

it.each(Object.values(submitted).flatMap((operation, index) =>
  Object.entries(strangers).map(([who, visit]) => ({ name: Object.keys(submitted)[index], operation, who, visit })),
))("shows an unconfirmed $name to nobody but its sender: $who", async ({ operation, visit }) => {
  const view = await submitAndLose(operation);
  visit(view);
  await openDatabases();
  await screen.findByRole("button", { name: "Review worker tables" });
  expect(screen.queryByRole("button", { name: operation.check })).toBeNull();
});
