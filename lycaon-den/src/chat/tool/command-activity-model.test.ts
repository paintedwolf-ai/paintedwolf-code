import { describe, expect, it } from "vitest";
import { allCommandActivityPhases } from "../../api/enum-registries.ts";
import type { CommandActivity, CommandActivityPhase, CommandActivityStep, CommandProgramReceipt } from "../../api/types.ts";
import type { ToolPartView } from "./tool-part-model.ts";
import type { ActivitySpanEntry } from "../transcript/projection/transcript-item-model.ts";
import { FORM_PROGRAM_TOOLS } from "./command-activity-facts.ts";
import { commandActivityHeadline, commandActivityRank, createCommandActivityProjection } from "./command-activity-model.ts";

function fact(id: string, overrides: Partial<CommandActivity> = {}): CommandActivity {
  return { id, group: "Exploring project files", headline_tier: 1, phase: "inspect", label: "Read source", subject: "source.rs", state: "completed", outcome: "Exited 0", status_code: 0, execution_ids: [id], spans: [], ...overrides };
}
function step(id: string): CommandActivityStep {
  return { id, command: `run ${id}`, count: 1, running: 0, waiting: 0, failed: 0, refused: 0, interrupted: 0, state: "completed", outcome: "Exited 0" };
}
function entry(id: string, facts?: CommandActivity[], tool = "command"): ActivitySpanEntry {
  const program = facts ? { id: `program:${id}`, activities: facts, state: "completed", source_ref: "source" } as CommandProgramReceipt : undefined;
  return { kind: "tool", part: { id, toolCallId: id, assistantMessageId: "assistant", messageId: "result", tool, kind: "command", status: "completed", commandProgram: program } };
}
function decision(key: string): ActivitySpanEntry {
  return { kind: "turn_load", key, row: { key, role: "tools", assistantMessageId: "assistant", anchorMessageId: "result", load: {} } as never };
}
function parts(entries: ActivitySpanEntry[]): ToolPartView[] { return entries.flatMap(entry => entry.kind === "tool" ? [entry.part] : []); }

describe("command activity composition", () => {
 it("splits one call without changing the first row identity", () => {
  const project = createCommandActivityProjection();
  const rows = parts(project([entry("call", [fact("build"), fact("test")])]));
  expect(rows.map(row => row.id)).toEqual(["call", "call:activity:test"]);
 });
 it("keeps live rows when a displayed call settles without activity facts", () => {
  const project = createCommandActivityProjection();
  const live = entry("call", [fact("build", { state: "running" }), fact("test", { state: "waiting" })]);
  const keys = parts(project([live])).map(row => row.id);
  const settled = entry("call", []);
  if (settled.kind !== "tool") throw new Error("Expected a tool entry");
  settled.part.shownInFlight = true;
  const rows = parts(project([settled]));
  expect(rows.map(row => row.id)).toEqual(keys);
  expect(rows.map(row => row.commandActivity?.fact.state)).toEqual(["unknown", "unknown"]);
 });
 it("takes failure from host activity state while preserving raw exit codes", () => {
  const project = createCommandActivityProjection();
  const rows = parts(project([entry("call", [
   fact("no-match", { status_code: 1 }),
   fact("closed", { status_code: 141 }),
   fact("failed", { status_code: 1, state: "failed" }),
  ])]));
  expect(rows.map(row => row.status)).toEqual(["completed", "completed", "error"]);
  expect(rows.map(row => row.commandActivity?.fact.status_code)).toEqual([1, 141, 1]);
 });
 it("coalesces consecutive read-only calls into the established row", () => {
  const project = createCommandActivityProjection();
  const first = entry("a", [fact("read-a")]);
  const before = parts(project([first]));
  const after = parts(project([first, entry("b", [fact("read-b")])]));
  expect(after.map(row => row.id)).toEqual([before[0]!.id]);
  expect(after[0]!.commandActivity!.calls.map(call => call.toolCallId)).toEqual(["a", "b"]);
  expect(after[0]!.commandActivity!.members.map(member => member.id)).toEqual(["read-a", "read-b"]);
  expect(after[0]!.commandActivity!.receiptScopes).toEqual([{ programId: "program:a", activityId: "read-a" }, { programId: "program:b", activityId: "read-b" }]);
 });
 it("keeps an activity visible when an earlier receipt arrives", () => {
  const project = createCommandActivityProjection();
  const earlier = entry("comparison");
  const later = entry("closure", [fact("grep"), fact("yes", { phase: "execute", label: "Run process" })]);
  const live = parts(project([earlier, later])).filter(row => row.toolCallId === "closure");
  const settled = parts(project([entry("comparison", [fact("compare")]), later]));
  expect(settled.filter(row => row.toolCallId === "closure").map(row => row.id)).toEqual(live.map(row => row.id));
 });
 it("keeps coalescing idempotent across re-projections", () => {
  const project = createCommandActivityProjection();
  const entries = [entry("a", [fact("a", { execution_count: 2, steps: [step("s1")] })]), entry("b", [fact("b", { execution_count: 3, steps: [step("s2")] })])];
  const once = parts(project(entries));
  const twice = parts(project(entries));
  expect(twice.map(row => row.id)).toEqual(once.map(row => row.id));
  expect(twice[0]!.commandActivity!.fact.steps?.map(item => item.id)).toEqual(["s1", "s2"]);
  expect(twice[0]!.commandActivity!.fact.execution_count).toBe(5);
 });
 it("keeps a coalesced call after it fails and rolls the row to error", () => {
  const project = createCommandActivityProjection();
  const first = entry("a", [fact("a")]);
  project([first]);
  const failed = entry("b", [fact("b", { state: "failed", outcome: "Exited 1", status_code: 1 })]);
  const rows = parts(project([first, failed]));
  expect(rows).toHaveLength(1);
  expect(rows[0]!.status).toBe("error");
  expect(rows[0]!.commandActivity!.calls.map(call => call.toolCallId)).toEqual(["a", "b"]);
 });
 it("updates repeated work in one row without retaining individual executions", () => {
  const project = createCommandActivityProjection();
  const before = parts(project([entry("a", [fact("find", { execution_count: 1 })])]));
  const after = parts(project([entry("a", [fact("find", { execution_count: 10705, failed_count: 1 })])]));
  expect(after.map(row => row.id)).toEqual(before.map(row => row.id));
  expect(after[0]!.commandActivity!.fact.execution_count).toBe(10705);
  expect(after[0]!.commandActivity!.fact.failed_count).toBe(1);
 });
 it("keeps labels, targets and positions stable while outcomes change", () => {
  const project = createCommandActivityProjection();
  project([entry("a", [fact("a", { state: "running", outcome: "Running" })])]);
  const [row] = parts(project([entry("a", [fact("a", { label: "Different", subject: "different", state: "failed", outcome: "Failed" })])]));
  expect(row!.commandActivity!.fact.label).toBe("Read source");
  expect(row!.title).toBe("source.rs");
  expect(row!.status).toBe("error");
 });
 it("does not fold across a mutation or other transcript boundary", () => {
  const project = createCommandActivityProjection();
  const rows = project([entry("a", [fact("a", {})]), entry("edit", [fact("edit", { label: "Change files", phase: "mutate" })]), entry("b", [fact("b", {})])]);
  expect(rows).toHaveLength(3);
 });
 it("starts a new row below a mutation when a later call inspects again", () => {
  const project = createCommandActivityProjection();
  const rows = parts(project([
   entry("a", [fact("a")]),
   entry("b", [fact("b", { group: "Changing files", label: "Change files", phase: "mutate" })]),
   entry("c", [fact("c")]),
  ]));
  expect(rows.map(row => row.id)).toEqual(["a", "b", "c"]);
 });
 it("does not fold an inspect call into a background job launch", () => {
  const project = createCommandActivityProjection();
  const rows = parts(project([entry("launch", [fact("job", { label: "Run process", job_handle: "job-1" })]), entry("a", [fact("a")])]));
  expect(rows.map(row => row.id)).toEqual(["launch", "a"]);
 });
 it("does not coalesce across a decision row", () => {
  const project = createCommandActivityProjection();
  const rows = parts(project([entry("a", [fact("a")]), decision("d"), entry("b", [fact("b")])]));
  expect(rows.map(row => row.id)).toEqual(["a", "b"]);
  expect(rows[1]!.commandActivity!.decisions?.length).toBe(1);
 });
 it("uses live facts before the canonical result arrives", () => {
  const project = createCommandActivityProjection();
  const row = entry("a");
  if (row.kind === "tool") row.part.status = "running";
  expect(project([row])).toHaveLength(0);
  const rows = parts(project([row], () => ({ id: "live", activities: [fact("live")], state: "running" }) as CommandProgramReceipt));
  expect(rows[0]!.id).toBe("a");
 });
});

it("appends late starts after visible rows instead of inserting above them", () => {
 const project = createCommandActivityProjection();
 const a = entry("a", [fact("a")]);
 const b = entry("b", [fact("b", { group: "Changing files", label: "Change files", phase: "mutate" })]);
 project([a,b]);
 const rows = parts(project([entry("a", [fact("a"),fact("late")]),b]));
 expect(rows.map(row=>row.id)).toEqual(["a","b","a:activity:late"]);
});

it("updates an established job activity with output reads", () => {
 const project = createCommandActivityProjection();
 const launch = entry("launch", [fact("process", { label: "Run process", job_handle: "job-1" })]);
 project([launch]);
 const read = entry("read");
 if (read.kind === "tool") { read.part.tool = "command_output"; read.part.args = { handle: "job-1" }; }
 const rows = parts(project([launch, read]));
 expect(rows).toHaveLength(1);
 expect(rows[0]!.id).toBe("launch");
 expect(rows[0]!.commandActivity!.calls.map(call=>call.toolCallId)).toEqual(["launch","read"]);
 expect(rows[0]!.commandActivity!.outputReads).toBe(1);
});

it("folds output observations when the launch is outside the transcript window", () => {
 const project = createCommandActivityProjection();
 const reads = ["a","b"].map(id => {
  const row = entry(id);
  if (row.kind === "tool") { row.part.tool = "command_output"; row.part.args = { handle: "job-1" }; }
  return row;
 });
 const rows = parts(project(reads));
 expect(rows).toHaveLength(1);
 expect(rows[0]!.commandActivity!.outputReads).toBe(2);
});

it("does not absorb an already visible output row when launch facts arrive later", () => {
 const project = createCommandActivityProjection();
 const read = entry("read");
 if (read.kind === "tool") { read.part.tool = "command_output"; read.part.args = { handle: "job-1" }; }
 const launch = entry("launch");
 if (launch.kind === "tool") launch.part.status = "running";
 expect(parts(project([launch,read])).map(row=>row.id)).toEqual(["read"]);
 const rows=parts(project([entry("launch",[fact("job",{ job_handle:"job-1" })]),read]));
 expect(rows.map(row=>row.id)).toEqual(["read","launch"]);
});

it("retains live activity rows when the terminal receipt has no presentation snapshot", () => {
 const project=createCommandActivityProjection();
 project([entry("a",[fact("read",{state:"running",outcome:"Running"})])]);
 const terminal=entry("a");
 if(terminal.kind==="tool") terminal.part.commandProgram={id:"program:a",state:"completed"} as CommandProgramReceipt;
 const row=parts(project([terminal]))[0]!;
 expect(row.commandActivity!.fact.id).toBe("read");
 expect(row.status).toBe("completed");
});


it("advances the headline by phase and never downgrades", () => {
 const project = createCommandActivityProjection();
 const reads = entry("read", [fact("read")]);
 const readRows = project([reads]);
 expect(commandActivityHeadline(readRows, "Running commands")).toBe("Exploring project files");
 const build = entry("build", [fact("build", { group: "Running programs", phase: "execute", state: "running" })]);
 const rows = project([reads, build]);
 expect(rows).toHaveLength(2);
 expect(commandActivityHeadline(rows, "Running commands")).toBe("Running programs");
 expect(commandActivityHeadline(readRows, "Running commands")).toBe("Exploring project files");
 expect(commandActivityHeadline([], "Inspecting changes")).toBe("Inspecting changes");
});

it("ranks the span headline by the declared phase, then the declared tier", () => {
 const headline = (...facts: CommandActivity[]) => commandActivityHeadline(createCommandActivityProjection()(facts.map(f => entry(f.id, [f]))), "Working");
 const declaredPhases = allCommandActivityPhases();
 const phasePriority: Record<CommandActivityPhase, number> = { inspect: 0, execute: 1, mutate: 2 };
 const phases: readonly (CommandActivityPhase | "future_phase" | undefined)[] = [undefined, ...declaredPhases, "future_phase"];
 const tiers = [0, 1, 2] as const;
 const isDeclared = (phase: (typeof phases)[number]): phase is CommandActivityPhase =>
  phase !== undefined && (declaredPhases as readonly string[]).includes(phase);
 const ranked = phases.flatMap(phase => tiers.map(tier => ({
  phase,
  tier,
  rank: commandActivityRank(fact("x", { phase: phase as CommandActivity["phase"], headline_tier: tier })),
 })));
 for (const a of ranked) {
  if (!isDeclared(a.phase)) {
   expect(a.rank).toBe(0);
   for (const b of ranked) {
    if (isDeclared(b.phase)) expect(b.rank).toBeGreaterThan(a.rank);
   }
   continue;
  }
  expect(a.rank).toBeGreaterThan(0);
  for (const b of ranked) {
   if (!isDeclared(b.phase)) continue;
   const expectedOrder = phasePriority[a.phase] !== phasePriority[b.phase]
    ? Math.sign(phasePriority[a.phase] - phasePriority[b.phase])
    : Math.sign(a.tier - b.tier);
   expect(Math.sign(a.rank - b.rank)).toBe(expectedOrder);
  }
 }
 for (let i = 0; i < declaredPhases.length; i++) {
  for (let j = i + 1; j < declaredPhases.length; j++) {
   const lower = phasePriority[declaredPhases[i]!] < phasePriority[declaredPhases[j]!] ? declaredPhases[i]! : declaredPhases[j]!;
   const higher = lower === declaredPhases[i]! ? declaredPhases[j]! : declaredPhases[i]!;
   expect(headline(fact("a", { group: "Lower", phase: lower, headline_tier: 2 }), fact("b", { group: "Higher", phase: higher, headline_tier: 0 }))).toBe("Higher");
   expect(headline(fact("a", { group: "Higher", phase: higher, headline_tier: 0 }), fact("b", { group: "Lower", phase: lower, headline_tier: 2 }))).toBe("Higher");
  }
 }
 for (const phase of declaredPhases) {
  for (const invalid of [undefined, -1, 0.5, 3, 100, NaN, Infinity, "2"]) {
   const legacy = fact("a", { group: "Legacy", phase, headline_tier: invalid as number });
   const current = fact("b", { group: "Current", phase, headline_tier: 1 });
   expect(commandActivityRank(legacy)).toBe(commandActivityRank(fact("x", { phase, headline_tier: 0 })));
   expect(headline(legacy, current)).toBe("Current");
   expect(headline(current, legacy)).toBe("Current");
  }
  for (const control of [undefined, "future_phase" as CommandActivity["phase"]]) {
   expect(headline(fact("a", { group: "Control", phase: control, headline_tier: 2 }), fact("b", { group: "Declared", phase, headline_tier: 0 }))).toBe("Declared");
  }
  for (const tier of tiers) {
   expect(headline(fact("a", { group: "First", phase, headline_tier: tier }), fact("b", { group: "Second", phase, headline_tier: tier }))).toBe("First");
  }
  expect(headline(fact("a", { group: "Lower", phase, headline_tier: 0 }), fact("b", { group: "Higher", phase, headline_tier: 2 }))).toBe("Higher");
 }
 expect(headline(fact("a", { group: "Absent", phase: undefined, headline_tier: 2 }), fact("b", { group: "Unknown", phase: "future_phase" as CommandActivity["phase"], headline_tier: 2 }))).toBe("Absent");
});

it("holds running FormTool calls back and coalesces the settled inspect sequence (AT-ACT-PROJ-01)", () => {
 const project = createCommandActivityProjection();
 const formTools = [...FORM_PROGRAM_TOOLS];
 const running = formTools.map((tool, index) => {
  const row = entry(`call-${index}`, undefined, tool);
  if (row.kind === "tool") row.part.status = "running";
  return row;
 });
 expect(project(running)).toHaveLength(0);
 const settled = formTools.map((tool, index) => entry(`call-${index}`, [fact(`fact-${index}`)], tool));
 const rows = parts(project(settled));
 expect(rows).toHaveLength(1);
 expect(rows[0]!.id).toBe("call-0");
 expect(rows[0]!.commandActivity!.calls.map(call => call.toolCallId)).toEqual(["call-0", "call-1", "call-2", "call-3"]);
 expect(rows[0]!.commandActivity!.members.map(member => member.id)).toEqual(["fact-0", "fact-1", "fact-2", "fact-3"]);
 expect(rows[0]!.commandActivity!.receiptScopes.map(scope => scope.programId)).toEqual(["program:call-0", "program:call-1", "program:call-2", "program:call-3"]);
 const interrupted = parts(project([
  entry("side-a", [fact("side-a")], "summarize"),
  entry("read", undefined, "read"),
  entry("side-b", [fact("side-b")], "survey_repo"),
 ]));
 expect(interrupted.map(row => row.id)).toEqual(["side-a", "read", "side-b"]);
 const jobBetween = parts(project([
  entry("side-c", [fact("side-c")], "summarize"),
  entry("job", [fact("job-fact", { label: "Run process", job_handle: "job-1" })]),
  entry("side-d", [fact("side-d")], "code_rewrite"),
 ]));
 expect(jobBetween.map(row => row.id)).toEqual(["side-c", "job", "side-d"]);
});

it("keeps a program-level failure visible after successful child activities", () => {
 const project=createCommandActivityProjection();
 const before=entry("call",[fact("read")]);
 project([before]);
 const failed=entry("call",[fact("read")]);
 if(failed.kind==="tool") failed.part.commandProgram={...failed.part.commandProgram!,state:"failed",stop_code:"PROGRAM_TRACE_LIMIT"};
 const rows=parts(project([failed]));
 expect(rows.map(row=>row.id)).toEqual(["call","call:activity:program:call:result"]);
 expect(rows[0]!.status).toBe("completed");
 expect(rows[1]!.status).toBe("error");
 expect(rows[1]!.commandActivity!.fact.subject).toBe("PROGRAM_TRACE_LIMIT");
});

describe("receipt scopes", () => {
 function scopes(entries: ActivitySpanEntry[]) {
  return parts(createCommandActivityProjection()(entries)).map(row => row.commandActivity!.receiptScopes);
 }
 it("records each folded program's own activity in call order", () => {
  expect(scopes([entry("a", [fact("read-a")]), entry("b", [fact("read-b")]), entry("c", [fact("read-c")])])).toEqual([[
   { programId: "program:a", activityId: "read-a" }, { programId: "program:b", activityId: "read-b" }, { programId: "program:c", activityId: "read-c" },
  ]]);
 });
 it("records a fact without executions as its whole program", () => {
  expect(scopes([entry("a", [fact("refused", { execution_ids: [], state: "refused" })])])).toEqual([[{ programId: "program:a" }]]);
 });
 it("records one scope per row when a call splits into rows", () => {
  expect(scopes([entry("call", [fact("build", { phase: "execute", group: "Running commands" }), fact("test", { phase: "execute", group: "Running programs" })])])).toEqual([
   [{ programId: "program:call", activityId: "build" }], [{ programId: "program:call", activityId: "test" }],
  ]);
 });
 it("keeps a repeated scope once and lets a whole program replace its activities in place", () => {
  // Calls that ran under one program carry its id with their own facts.
  const onProgramA = (id: string, facts: CommandActivity[]): ActivitySpanEntry => {
   const value = entry(id, facts);
   if (value.kind === "tool" && value.part.commandProgram) value.part.commandProgram = { ...value.part.commandProgram, id: "program:a" };
   return value;
  };
  expect(scopes([entry("a", [fact("read-a")]), onProgramA("b", [fact("read-a")])])).toEqual([[{ programId: "program:a", activityId: "read-a" }]]);
  expect(scopes([entry("a", [fact("read-a")]), entry("b", [fact("read-b")]), onProgramA("c", [fact("read-c", { execution_ids: [] })])])).toEqual([[{ programId: "program:a" }, { programId: "program:b", activityId: "read-b" }]]);
  expect(scopes([entry("a", [fact("read-a", { execution_ids: [] })]), onProgramA("b", [fact("read-b")])])).toEqual([[{ programId: "program:a" }]]);
 });
 it("records nothing for a call without a recorded program", () => {
  expect(parts(createCommandActivityProjection()([entry("plain")])).map(row => row.commandActivity?.receiptScopes)).toEqual([undefined]);
 });
});

it("attaches command_output by host handle, keeps it attached across argless updates, and ignores unrelated reads without a handle", () => {
 const project = createCommandActivityProjection();
 const launch = entry("launch", [fact("job", { label: "Run process", job_handle: "job-1" })]);
 const withHandle = entry("out-1", undefined, "command_output");
 if (withHandle.kind === "tool") withHandle.part.args = { handle: "job-1" };
 const attached = parts(project([launch, withHandle]));
 expect(attached).toHaveLength(1);
 expect(attached[0]!.commandActivity?.outputReads).toBe(1);

 // A later event of the same call without args stays attached instead of jumping out of its card.
 const sameCallWithoutArgs = entry("out-1", undefined, "command_output");
 if (sameCallWithoutArgs.kind === "tool") sameCallWithoutArgs.part.args = {};
 const kept = parts(project([launch, sameCallWithoutArgs]));
 expect(kept).toHaveLength(1);
 expect(kept[0]!.id).toBe("launch");
 expect(kept[0]!.commandActivity?.outputReads).toBe(1);

 // A different command_output call with no handle does not attach to the earlier launch.
 const unrelatedWithoutHandle = entry("out-2", undefined, "command_output");
 if (unrelatedWithoutHandle.kind === "tool") unrelatedWithoutHandle.part.args = {};
 const rows = parts(project([launch, sameCallWithoutArgs, unrelatedWithoutHandle]));
 expect(rows.map((row) => row.id)).toEqual(["launch", "out-2"]);
 expect(rows[0]!.commandActivity?.outputReads).toBe(1);
});
