import { expect, it, vi, beforeEach } from "vitest";
import { createSignal } from "solid-js";
import { render, waitFor } from "@solidjs/testing-library";
import type { ActivitySpanEntry } from "../transcript/projection/transcript-item-model.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { CommandProgramReceipt } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { useCommandActivitySnapshots } from "./command-activity-snapshots.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { clearCommandActivities, observeCommandActivity } from "./command-activity-live.ts";
vi.mock("../../platform/connection/app-connection.ts", () => ({ getLycaonClient: vi.fn() }));

const program = { id: "retained-program", state: "completed", activity_revision: 10 } as CommandProgramReceipt;
const entry: Extract<ActivitySpanEntry, {kind:"tool"}> = { kind:"tool",part:{id:"row",toolCallId:"call",tool:"command",kind:"command",status:"completed",assistantMessageId:"assistant",messageId:"result",commandProgram:program} };
beforeEach(() => { vi.clearAllMocks(); clearCommandActivities("session"); });

it("resolves whole-program structural facts before presenting retained rows", async () => {
 const fact={id:"find",label:"Find paths",subject:"*.go",group:"Exploring project files",state:"completed",outcome:"Finished",execution_ids:["find"],spans:[],steps:[],execution_count:10705};
 const get=vi.fn().mockResolvedValue({program,activities:[fact],executions:[],nodes:[]});
 vi.mocked(getLycaonClient).mockReturnValue(stubClient({getCommandProgramReceipt:get}));
 const view=render(()=>{
  const snapshot=useCommandActivitySnapshots(()=>[entry],()=>"session");
  return <span>{snapshot(entry.part)?.activities?.[0]?.execution_count ?? "Loading"}</span>;
 });
 await waitFor(()=>expect(view.container.textContent).toBe("10705"));
 expect(get).toHaveBeenCalledOnce();
 expect(get).toHaveBeenCalledWith("session","retained-program",{limit:1});
});

it("preserves a command fallback when the host summary is unavailable", async () => {
 vi.mocked(getLycaonClient).mockReturnValue(stubClient({getCommandProgramReceipt:vi.fn().mockRejectedValue(new Error("offline"))}));
 const view=render(()=>{
  const snapshot=useCommandActivitySnapshots(()=>[entry],()=>"session");
  return <span>{snapshot(entry.part)?.activities === undefined ? "Recorded command" : "Loading"}</span>;
 });
 await waitFor(()=>expect(view.container.textContent).toBe("Recorded command"));
});

it("keeps the recorded failure when the command receipt expired", async () => {
 const expired = row({ id: "expired-program", state: "failed", activity_revision: 4 } as CommandProgramReceipt, "expired-call");
 const get = vi.fn().mockRejectedValue(new LycaonApiError("Command program not found", 404, "command_program_not_found"));
 vi.mocked(getLycaonClient).mockReturnValue(stubClient({ getCommandProgramReceipt: get }));

 let resolve!: ReturnType<typeof useCommandActivitySnapshots>;
 const view = render(() => {
  resolve = useCommandActivitySnapshots(() => [expired], () => "session");
  return null;
 });
 await waitFor(() => expect(get).toHaveBeenCalledWith("session", "expired-program", { limit: 1 }));
 await new Promise((done) => setTimeout(done, 0));

 const shown = resolve(expired.part);
 expect(shown?.activities).toBeUndefined();
 expect(shown?.state).toBe("failed");
 expect(shown?.status_code).toBeUndefined();
 view.unmount();
});

const STATES: CommandProgramReceipt["state"][] = ["running", "waiting", "completed", "failed", "rejected", "interrupted"];
function saved(state: CommandProgramReceipt["state"], steps: boolean): CommandProgramReceipt {
 const fact = { id: "server", label: "Run process", subject: "python3 -m http.server 8000", group: "Running programs", state, outcome: state, execution_ids: ["python"], spans: [], ...(steps ? { steps: [] } : {}) };
 return { id: `program-${state}-${steps}`, state, activity_revision: 15, activities: [fact] } as unknown as CommandProgramReceipt;
}
function row(program: CommandProgramReceipt, call: string): Extract<ActivitySpanEntry, { kind: "tool" }> {
 return { kind: "tool", part: { id: `row-${call}`, toolCallId: call, tool: "command", kind: "command", status: "running", assistantMessageId: "assistant", messageId: "result", commandProgram: program } };
}

// Every saved program, with or without recorded steps and a live event,
// resolves to the newest view: a newer live event as is, a settled program with
// steps as saved, and anything else from the host's receipt, keeping an
// unsettled program's recorded rows while that request is pending.
it("resolves every saved program to its newest view", async () => {
 for (const state of STATES) for (const steps of [false, true]) for (const revision of [undefined, 14, 15, 17]) {
  vi.clearAllMocks(); clearCommandActivities("session");
  const persisted = saved(state, steps), call = `call-${state}-${steps}-${revision}`;
  const receipt = { ...saved("completed", true), id: persisted.id, activity_revision: 16 };
  const observed = { ...saved("failed", true), id: persisted.id, activity_revision: revision };
  if (revision !== undefined) observeCommandActivity({ session_id: "session", tool_call_id: call, tool_name: "command", activity_id: "lease", kind: "running_tool", status: "done", role: "coordinator", seq: 1, epoch: "epoch-1", started_at: "2026-11-13T05:09:44Z", progress: { phase: "executing", files_searched: 0, files_skipped: 0, matches: 0, command_program: observed } });
  let answer: (value: unknown) => void = () => {};
  const get = vi.fn().mockReturnValue(new Promise(resolve => { answer = resolve; }));
  vi.mocked(getLycaonClient).mockReturnValue(stubClient({ getCommandProgramReceipt: get }));
  const entry = row(persisted, call);
  let resolve!: ReturnType<typeof useCommandActivitySnapshots>;
  const view = render(() => { resolve = useCommandActivitySnapshots(() => [entry], () => "session"); return null; });
  const active = state === "running" || state === "waiting";
  const live = revision === 17 || (revision === 15 && active);
  const requested = !live && (active || !steps);
  if (live) expect(resolve(entry.part)).toEqual(observed);
  else if (!requested) expect(resolve(entry.part)).toBeUndefined();
  else expect(resolve(entry.part)).toEqual(active ? persisted : { ...persisted, activities: [] });
  answer({ program: receipt, activities: receipt.activities, executions: [], nodes: [] });
  if (requested) await waitFor(() => expect(resolve(entry.part)).toEqual(receipt));
  expect(get).toHaveBeenCalledTimes(requested ? 1 : 0);
  if (requested) expect(get).toHaveBeenCalledWith("session", persisted.id, { limit: 1 });
  view.unmount();
 }
});

it("shares one read across concurrent consumers and reuses empty terminal summaries on remount", async () => {
 const get = vi.fn().mockResolvedValue({ program: { ...program, activity_revision: 11 }, activities: [], executions: [], nodes: [] });
 vi.mocked(getLycaonClient).mockReturnValue(stubClient({ getCommandProgramReceipt: get }));
 const mount = () => render(() => {
  const snapshot = useCommandActivitySnapshots(() => [entry], () => "session");
  return <span>{snapshot(entry.part)?.activity_revision}</span>;
 });
 const a = mount();
 const b = mount();
 await waitFor(() => expect([a.container.textContent, b.container.textContent]).toEqual(["11", "11"]));
 expect(get).toHaveBeenCalledTimes(1);
 a.unmount();
 b.unmount();

 const c = mount();
 expect(c.container.textContent).toBe("11");
 expect(get).toHaveBeenCalledTimes(1);
 c.unmount();
});

it("refreshes on revision or client change, retries after failure, and evicts beyond 32 entries", async () => {
 const revision = 20;
 let failFirst = true;
 const firstClient = stubClient({
  getCommandProgramReceipt: vi.fn(async (_sid, id) => {
   if (id === "fail-program" && failFirst) {
    failFirst = false;
    throw new Error("transient");
   }
   return { program: { id, state: "completed", activity_revision: revision }, activities: [], executions: [], nodes: [] };
  }),
 });
 vi.mocked(getLycaonClient).mockReturnValue(firstClient);

 // Failed read is not cached and retries cleanly on remount.
 const failEntry = row({ id: "fail-program", state: "completed", activity_revision: 1 } as CommandProgramReceipt, "fail-call");
 const failView = render(() => {
  const s = useCommandActivitySnapshots(() => [failEntry], () => "session");
  return <span>{s(failEntry.part)?.activities === undefined ? "err" : "ok"}</span>;
 });
 await waitFor(() => expect(vi.mocked(firstClient.getCommandProgramReceipt)).toHaveBeenCalledTimes(1));
 await waitFor(() => expect(failView.container.textContent).toBe("err"));
 failView.unmount();

 const retryView = render(() => {
  const s = useCommandActivitySnapshots(() => [failEntry], () => "session");
  return <span>{s(failEntry.part)?.activity_revision ?? "err"}</span>;
 });
 await waitFor(() => expect(retryView.container.textContent).toBe(String(revision)));
 expect(vi.mocked(firstClient.getCommandProgramReceipt)).toHaveBeenCalledTimes(2);
 retryView.unmount();

 // Traverse 39 distinct keys under the 32-entry budget; oldest is evicted and re-fetched.
 for (let i = 0; i < 39; i++) {
  const e = row({ id: `prog-${i}`, state: "completed", activity_revision: 1 } as CommandProgramReceipt, `call-${i}`);
  const v = render(() => {
   const s = useCommandActivitySnapshots(() => [e], () => "session");
   return <span>{s(e.part)?.id ?? ""}</span>;
  });
  await waitFor(() => expect(v.container.textContent).toBe(`prog-${i}`));
  v.unmount();
 }
 const callsBefore = vi.mocked(firstClient.getCommandProgramReceipt).mock.calls.length;
 const evictedEntry = row({ id: "prog-0", state: "completed", activity_revision: 1 } as CommandProgramReceipt, "call-0");
 const evictedView = render(() => {
  const s = useCommandActivitySnapshots(() => [evictedEntry], () => "session");
  return <span>{s(evictedEntry.part)?.id ?? ""}</span>;
 });
 await waitFor(() => expect(evictedView.container.textContent).toBe("prog-0"));
 expect(vi.mocked(firstClient.getCommandProgramReceipt).mock.calls.length).toBe(callsBefore + 1);
 evictedView.unmount();

 // Client change does not reuse the previous client's cache.
 const secondClient = stubClient({
  getCommandProgramReceipt: vi.fn(async (_sid, id) => ({
   program: { id, state: "completed", activity_revision: 99 },
   activities: [], executions: [], nodes: [],
  })),
 });
 vi.mocked(getLycaonClient).mockReturnValue(secondClient);
 const warmOnFirst = row({ id: "prog-38", state: "completed", activity_revision: 1 } as CommandProgramReceipt, "call-38");
 const secondView = render(() => {
  const s = useCommandActivitySnapshots(() => [warmOnFirst], () => "session");
  return <span>{s(warmOnFirst.part)?.activity_revision ?? ""}</span>;
 });
 await waitFor(() => expect(secondView.container.textContent).toBe("99"));
 expect(secondClient.getCommandProgramReceipt).toHaveBeenCalledTimes(1);
 secondView.unmount();
});

it("refuses to cache a stale receipt revision and retries on remount to recover", async () => {
 let attempt = 0;
 const get = vi.fn(async () => {
  attempt += 1;
  // First response lags at revision 9 despite program requesting revision 10.
  const rev = attempt === 1 ? 9 : 10;
  return {
   program: { ...program, activity_revision: rev },
   activities: rev === 10 ? [{ id: "done", label: "Run", subject: "ok", group: "Run", state: "completed", outcome: "ok", execution_ids: [], spans: [], steps: [] }] : [],
   executions: [],
   nodes: [],
  };
 });
 vi.mocked(getLycaonClient).mockReturnValue(stubClient({ getCommandProgramReceipt: get }));

 const first = render(() => {
  const s = useCommandActivitySnapshots(() => [entry], () => "session");
  return <span>{s(entry.part)?.activity_revision ?? ""}</span>;
 });
 await waitFor(() => expect(get).toHaveBeenCalledTimes(1));
 await new Promise((resolve) => setTimeout(resolve, 0));
 // Stale revision 9 never downgrades the canonical revision 10.
 expect(first.container.textContent).toBe("10");
 first.unmount();

 // Remount must re-fetch rather than serving stale revision 9 from cache.
 const second = render(() => {
  const s = useCommandActivitySnapshots(() => [entry], () => "session");
  return <span>{`${s(entry.part)?.activity_revision}:${s(entry.part)?.activities?.length ?? 0}`}</span>;
 });
 await waitFor(() => expect(second.container.textContent).toBe("10:1"));
 expect(get).toHaveBeenCalledTimes(2);
 second.unmount();
});

it("does not re-fetch already-settled programs when pagination appends new entries", async () => {
 const progA = { id: "prog-a", state: "completed", activity_revision: 10 } as CommandProgramReceipt;
 const progB = { id: "prog-b", state: "completed", activity_revision: 11 } as CommandProgramReceipt;
 const entryA = row(progA, "call-a");
 const entryB = row(progB, "call-b");
 const factFor = (id: string) => ({ id, label: "Run", subject: id, group: "Running programs", state: "completed", outcome: "Finished", execution_ids: [id], spans: [], steps: [] });
 const get = vi.fn(async (_session: string, programId: string) => ({
  program: programId === "prog-a" ? progA : progB,
  activities: [factFor(programId)],
  executions: [],
  nodes: [],
 }));
 vi.mocked(getLycaonClient).mockReturnValue(stubClient({ getCommandProgramReceipt: get }));

 const [entries, setEntries] = createSignal<readonly ActivitySpanEntry[]>([entryA]);
 let resolve!: ReturnType<typeof useCommandActivitySnapshots>;
 const view = render(() => {
  resolve = useCommandActivitySnapshots(entries, () => "session");
  return <span>{resolve(entryA.part)?.activities?.[0]?.id ?? "loading"}:{resolve(entryB.part)?.activities?.[0]?.id ?? "none"}</span>;
 });
 await waitFor(() => expect(view.container.textContent).toBe("prog-a:none"));
 expect(get).toHaveBeenCalledTimes(1);

 setEntries([entryA, entryB]);
 await waitFor(() => expect(view.container.textContent).toBe("prog-a:prog-b"));
 expect(get).toHaveBeenCalledTimes(2);
 expect(get).toHaveBeenNthCalledWith(1, "session", "prog-a", { limit: 1 });
 expect(get).toHaveBeenNthCalledWith(2, "session", "prog-b", { limit: 1 });
 view.unmount();
});

it("reuses cached settled snapshots on remount while keeping running programs live and sessions isolated", async () => {
 const settled = { id: "prog-settled", state: "completed", activity_revision: 4 } as CommandProgramReceipt;
 const running = { id: "prog-running", state: "running", activity_revision: 5 } as CommandProgramReceipt;
 const settledEntry = row(settled, "call-settled");
 const runningEntry = row(running, "call-running");
 const fact = { id: "act", label: "Run", subject: "cmd", group: "Running programs", state: "completed", outcome: "Finished", execution_ids: ["x"], spans: [], steps: [] };
 const get = vi.fn(async (_session: string, programId: string) => ({
  program: programId === "prog-settled" ? settled : running,
  activities: [fact],
  executions: [],
  nodes: [],
 }));
 const client = stubClient({ getCommandProgramReceipt: get });
 vi.mocked(getLycaonClient).mockReturnValue(client);

 const first = render(() => {
  const snapshot = useCommandActivitySnapshots(() => [settledEntry], () => "session-1");
  return <span>{snapshot(settledEntry.part)?.activities?.[0]?.id ?? "loading"}</span>;
 });
 await waitFor(() => expect(first.container.textContent).toBe("act"));
 expect(get).toHaveBeenCalledTimes(1);
 first.unmount();

 // Remounting with the same client and session hits the settled cache with zero extra requests.
 const remounted = render(() => {
  const snapshot = useCommandActivitySnapshots(() => [settledEntry], () => "session-1");
  return <span>{snapshot(settledEntry.part)?.activities?.[0]?.id ?? "loading"}</span>;
 });
 expect(remounted.container.textContent).toBe("act");
 expect(get).toHaveBeenCalledTimes(1);
 remounted.unmount();

 // A different session does not share the cached snapshot.
 const otherSession = render(() => {
  const snapshot = useCommandActivitySnapshots(() => [settledEntry], () => "session-2");
  return <span>{snapshot(settledEntry.part)?.activities?.[0]?.id ?? "loading"}</span>;
 });
 await waitFor(() => expect(otherSession.container.textContent).toBe("act"));
 expect(get).toHaveBeenCalledTimes(2);
 otherSession.unmount();

 // Still-running programs are not cached, so remounting fetches fresh progress.
 const live1 = render(() => {
  const snapshot = useCommandActivitySnapshots(() => [runningEntry], () => "session-1");
  return <span>{snapshot(runningEntry.part)?.activities?.[0]?.id ?? "loading"}</span>;
 });
 await waitFor(() => expect(live1.container.textContent).toBe("act"));
 expect(get).toHaveBeenCalledTimes(3);
 live1.unmount();

 const live2 = render(() => {
  const snapshot = useCommandActivitySnapshots(() => [runningEntry], () => "session-1");
  return <span>{snapshot(runningEntry.part)?.activities?.[0]?.id ?? "loading"}</span>;
 });
 await waitFor(() => expect(get).toHaveBeenCalledTimes(4));
 live2.unmount();
});

it("re-fetches when an already-requested program advances its activity_revision with an unchanged ID set", async () => {
 const v10 = { id: "prog-adv", state: "running", activity_revision: 10 } as CommandProgramReceipt;
 const v11 = { id: "prog-adv", state: "completed", activity_revision: 11 } as CommandProgramReceipt;
 const fact10 = { id: "act-10", label: "Run", subject: "v10", group: "Running programs", state: "running", outcome: "running", execution_ids: ["x"], spans: [] };
 const fact11 = { id: "act-11", label: "Run", subject: "v11", group: "Running programs", state: "completed", outcome: "Finished", execution_ids: ["x"], spans: [], steps: [] };
 const get = vi.fn()
  .mockResolvedValueOnce({ program: v10, activities: [fact10], executions: [], nodes: [] })
  .mockResolvedValueOnce({ program: v11, activities: [fact11], executions: [], nodes: [] });
 vi.mocked(getLycaonClient).mockReturnValue(stubClient({ getCommandProgramReceipt: get }));

 const [entries, setEntries] = createSignal<readonly ActivitySpanEntry[]>([row(v10, "call-adv")]);
 const view = render(() => {
  const snapshot = useCommandActivitySnapshots(entries, () => "session");
  const label = () => {
   const current = entries()[0];
   return current?.kind === "tool" ? snapshot(current.part)?.activities?.[0]?.id ?? "loading" : "none";
  };
  return <span>{label()}</span>;
 });
 await waitFor(() => expect(view.container.textContent).toBe("act-10"));
 expect(get).toHaveBeenCalledTimes(1);

 setEntries([row(v11, "call-adv")]);
 await waitFor(() => expect(view.container.textContent).toBe("act-11"));
 expect(get).toHaveBeenCalledTimes(2);
 view.unmount();
});

it("prevents out-of-order downgrade when older settled or active responses resolve after a newer settled entry", async () => {
 const v10 = { id: "prog-ooo", state: "running", activity_revision: 10 } as CommandProgramReceipt;
 const v11 = { id: "prog-ooo", state: "completed", activity_revision: 11 } as CommandProgramReceipt;
 const v12 = { id: "prog-ooo", state: "completed", activity_revision: 12 } as CommandProgramReceipt;
 const fact = (id: string, state: CommandProgramReceipt["state"]) => ({ id, label: "Run", subject: id, group: "Running programs", state, outcome: state, execution_ids: [id], spans: [], steps: [] });
 const deferred: Array<(value: unknown) => void> = [];
 const get = vi.fn(() => new Promise(resolve => { deferred.push(resolve); }));
 const client = stubClient({ getCommandProgramReceipt: get });
 vi.mocked(getLycaonClient).mockReturnValue(client);

 const [entries, setEntries] = createSignal<readonly ActivitySpanEntry[]>([row(v10, "call-ooo")]);
 const view = render(() => {
  const snapshot = useCommandActivitySnapshots(entries, () => "session");
  const label = () => {
   const current = entries()[0];
   return current?.kind === "tool" ? snapshot(current.part)?.activities?.[0]?.id ?? "loading" : "none";
  };
  return <span>{label()}</span>;
 });
 await waitFor(() => expect(deferred).toHaveLength(1));

 // Advance to rev 11 and rev 12 while earlier requests are still in flight; resolve rev 12 first.
 setEntries([row(v11, "call-ooo")]);
 await waitFor(() => expect(deferred).toHaveLength(2));
 setEntries([row(v12, "call-ooo")]);
 await waitFor(() => expect(deferred).toHaveLength(3));
 deferred[2]?.({ program: v12, activities: [fact("rev-12", "completed")], executions: [], nodes: [] });
 await waitFor(() => expect(view.container.textContent).toBe("rev-12"));

 // Late older settled and active responses resolve afterward and must neither downgrade nor evict rev 12.
 deferred[1]?.({ program: v11, activities: [fact("rev-11-settled", "completed")], executions: [], nodes: [] });
 deferred[0]?.({ program: v10, activities: [fact("rev-10-active", "running")], executions: [], nodes: [] });
 await Promise.resolve();
 expect(view.container.textContent).toBe("rev-12");
 view.unmount();

 // Remounting must still serve the cached rev 12 without re-fetching.
 const remounted = render(() => {
  const snapshot = useCommandActivitySnapshots(() => [row(v12, "call-ooo")], () => "session");
  return <span>{snapshot(row(v12, "call-ooo").part)?.activities?.[0]?.id ?? "loading"}</span>;
 });
 expect(remounted.container.textContent).toBe("rev-12");
 expect(get).toHaveBeenCalledTimes(3);
 remounted.unmount();
});

it("keeps a fetched completion across delayed progress and remount", async () => {
 const active = saved("running", false);
 const completed = { ...saved("completed", true), id: active.id, activity_revision: 18 };
 const entry = row(active, "parked");
 const get = vi.fn().mockResolvedValue({ program: completed, activities: completed.activities, executions: [], nodes: [] });
 vi.mocked(getLycaonClient).mockReturnValue(stubClient({ getCommandProgramReceipt: get }));
 const mount = () => render(() => {
  const snapshot = useCommandActivitySnapshots(() => [entry], () => "session");
  return <span>{snapshot(entry.part)?.state}</span>;
 });
 const first = mount();
 await waitFor(() => expect(first.container.textContent).toBe("completed"));
 for (const revision of [16, 18]) {
  observeCommandActivity({ session_id: "session", tool_call_id: "parked", tool_name: "command", activity_id: "lease", kind: "running_tool", status: "active", role: "coordinator", seq: revision, epoch: "epoch-1", started_at: "2026-11-13T05:09:44Z", progress: { phase: "executing", files_searched: 0, files_skipped: 0, matches: 0, command_program: { ...active, activity_revision: revision } } });
  expect(first.container.textContent).toBe("completed");
 }
 first.unmount();
 const again = mount();
 expect(again.container.textContent).toBe("completed");
 expect(get).toHaveBeenCalledTimes(1);
 again.unmount();
});

it("retains healthy sibling summaries and continues loading later chunks when one summary fails", async () => {
 const progA = { id: "batch-fail-a", state: "completed", activity_revision: 1 } as CommandProgramReceipt;
 const progB = { id: "batch-ok-b", state: "completed", activity_revision: 1 } as CommandProgramReceipt;
 const progC = { id: "batch-ok-c", state: "completed", activity_revision: 1 } as CommandProgramReceipt;
 const entryA = row(progA, "call-batch-a");
 const entryB = row(progB, "call-batch-b");
 const entryC = row(progC, "call-batch-c");
 const factFor = (id: string) => ({ id, label: "Run", subject: id, group: "Running programs", state: "completed", outcome: "Finished", execution_ids: [id], spans: [], steps: [] });

 let failA = true;
 let inFlight = 0;
 let maxInFlight = 0;
 const get = vi.fn(async (_session: string, programId: string) => {
  inFlight += 1;
  maxInFlight = Math.max(maxInFlight, inFlight);
  await Promise.resolve();
  try {
   if (programId === "batch-fail-a" && failA) {
    throw new Error("transient failure");
   }
   const p = programId === "batch-fail-a" ? progA : programId === "batch-ok-b" ? progB : progC;
   return { program: p, activities: [factFor(`act-${programId}`)], executions: [], nodes: [] };
  } finally {
   inFlight -= 1;
  }
 });
 const client = stubClient({ getCommandProgramReceipt: get });
 vi.mocked(getLycaonClient).mockReturnValue(client);

 const view = render(() => {
  const snapshot = useCommandActivitySnapshots(() => [entryA, entryB, entryC], () => "session");
  return (
   <span>
    {[entryA, entryB, entryC].map((e) => {
     const resolved = snapshot(e.part);
     if (resolved?.activities === undefined) return "fallback";
     return resolved.activities[0]?.id ?? "loading";
    }).join("|")}
   </span>
  );
 });

 await waitFor(() => expect(view.container.textContent).toBe("fallback|act-batch-ok-b|act-batch-ok-c"));
 expect(maxInFlight).toBeLessThanOrEqual(2);
 view.unmount();

 // Retrying the failed key on remount succeeds while B and C remain served from cache.
 failA = false;
 const callsBeforeRetry = get.mock.calls.length;
 const retryView = render(() => {
  const snapshot = useCommandActivitySnapshots(() => [entryA, entryB, entryC], () => "session");
  return (
   <span>
    {[entryA, entryB, entryC].map((e) => snapshot(e.part)?.activities?.[0]?.id ?? "loading").join("|")}
   </span>
  );
 });
 await waitFor(() => expect(retryView.container.textContent).toBe("act-batch-fail-a|act-batch-ok-b|act-batch-ok-c"));
 expect(get.mock.calls.length).toBe(callsBeforeRetry + 1);
 retryView.unmount();
});

it("scopes snapshot failures by program revision so a newer revision shows as loading", async () => {
 const rev1 = { id: "prog-rev-fail", state: "completed", activity_revision: 1 } as CommandProgramReceipt;
 const rev2 = { id: "prog-rev-fail", state: "completed", activity_revision: 2 } as CommandProgramReceipt;
 const fact2 = { id: "act-rev-2", label: "Run", subject: "v2", group: "Running programs", state: "completed", outcome: "Finished", execution_ids: ["x"], spans: [], steps: [] };
 let resolveRev2!: (value: unknown) => void;
 let attempt = 0;
 const get = vi.fn(() => {
  attempt += 1;
  if (attempt === 1) return Promise.reject(new Error("rev 1 failed"));
  return new Promise((resolve) => { resolveRev2 = resolve; });
 });
 vi.mocked(getLycaonClient).mockReturnValue(stubClient({ getCommandProgramReceipt: get }));

 const [entries, setEntries] = createSignal<readonly ActivitySpanEntry[]>([row(rev1, "call-rev")]);
 const view = render(() => {
  const snapshot = useCommandActivitySnapshots(entries, () => "session");
  const status = () => {
   const current = entries()[0];
   if (current?.kind !== "tool") return "none";
   const resolved = snapshot(current.part);
   if (resolved?.activities === undefined) return "failed";
   return resolved.activities[0]?.id ?? "loading";
  };
  return <span>{status()}</span>;
 });

 await waitFor(() => expect(view.container.textContent).toBe("failed"));

 // Advancing to revision 2 while its fetch is in flight must show loading, not failed.
 setEntries([row(rev2, "call-rev")]);
 await waitFor(() => expect(get).toHaveBeenCalledTimes(2));
 expect(view.container.textContent).toBe("loading");

 resolveRev2({ program: rev2, activities: [fact2], executions: [], nodes: [] });
 await waitFor(() => expect(view.container.textContent).toBe("act-rev-2"));
 view.unmount();
});
