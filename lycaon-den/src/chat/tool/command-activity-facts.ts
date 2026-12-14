import type { CommandActivity, CommandActivityState, CommandProgramReceipt, CommandProgramState } from "../../api/types.ts";
import {
  isCommandActivityStateActive,
  isCommandActivityStateUnsuccessful,
  isCommandProgramStateUnsuccessful,
} from "../../api/vocab-groups.generated.ts";
import type { CommandReceiptScope } from "../transcript/content/chat-content-document.ts";
import type { ActivitySpanEntry } from "../transcript/projection/transcript-item-model.ts";
import { commandProgramActive, preferredCommandProgram } from "./command-activity-snapshots.ts";
import { presentedToolName } from "./presented-tool-name.ts";
import type { ToolPartView, ToolPartStatus } from "./tool-part-model.ts";
import { OUTPUT_READ_TOOLS } from "./tool-presentation.generated.ts";
import { FORM_PROGRAM_TOOLS } from "./tool-transcript-visibility.ts";

export { FORM_PROGRAM_TOOLS };

const OUTPUT_READ_TOOL_SET = new Set<string>(OUTPUT_READ_TOOLS);

export function isOutputReadTool(toolName: string): boolean {
  return OUTPUT_READ_TOOL_SET.has(presentedToolName(toolName));
}

export type CommandActivityView = {
  fact: CommandActivity;
  calls: ToolPartView[];
  members: CommandActivity[];
  receiptScopes: CommandReceiptScope[];
  outputReads?: number;
  outputReadFailed?: boolean;
  decisions?: Extract<ActivitySpanEntry, { kind: "turn_load" }>[];
};

export function receiptScope(program: string, fact?: CommandActivity): CommandReceiptScope {
  return fact?.execution_ids.length ? { programId: program, activityId: fact.id } : { programId: program };
}

/** A whole-program scope covers, and replaces, that program's activity scopes. */
export function addReceiptScope(scopes: CommandReceiptScope[], scope: CommandReceiptScope): void {
  const at = scopes.findIndex(known => known.programId === scope.programId);
  if (at < 0) {
    scopes.push(scope);
    return;
  }
  if (scopes.some(known => known.programId === scope.programId && (known.activityId === undefined || known.activityId === scope.activityId))) return;
  if (scope.activityId !== undefined) {
    scopes.push(scope);
    return;
  }
  const kept = scopes.filter(known => known.programId !== scope.programId);
  kept.splice(at, 0, scope);
  scopes.splice(0, scopes.length, ...kept);
}

function status(fact: CommandActivity): ToolPartStatus {
  if (isCommandActivityStateActive(fact.state)) return "running";
  if (isCommandActivityStateUnsuccessful(fact.state)) return "error";
  return "completed";
}

export function commandActivityStatus(activity: CommandActivityView): ToolPartStatus {
  if (activity.members.some(member => status(member) === "running")
    || (activity.outputReads && activity.calls.some(call => isOutputReadTool(call.tool) && call.status === "running"))) return "running";
  if (activity.outputReadFailed || activity.members.some(member => status(member) === "error")) return "error";
  return status(activity.fact);
}

/** Preserve visible facts missing from a receipt while keeping the receipt's current state. */
export function resolveCommandActivityProgram(
  part: ToolPartView,
  live: CommandProgramReceipt | undefined,
  remembered: CommandProgramReceipt | undefined,
): CommandProgramReceipt | undefined {
  const program = preferredCommandProgram(part.commandProgram, live);
  if (!program || !remembered?.activities?.length || program.id !== remembered.id) return program ?? remembered;
  const received = new Map(program.activities?.map(fact => [fact.id, fact]));
  const activities = remembered.activities.map(previous => {
    const current = received.get(previous.id);
    if (current) {
      received.delete(previous.id);
      return current;
    }
    if (!commandProgramActive(program) && status(previous) === "running") {
      return { ...previous, state: "unknown" as const, outcome: "Outcome unavailable", status_code: undefined };
    }
    return previous;
  });
  return { ...program, activities: [...activities, ...received.values()] };
}

const PROGRAM_TO_ACTIVITY_STATE = {
  running: "running",
  waiting: "waiting",
  completed: "completed",
  rejected: "refused",
  failed: "failed",
  interrupted: "interrupted",
} as const satisfies Record<CommandProgramState, CommandActivityState>;

function programOutcome(part: ToolPartView, program: CommandProgramReceipt): CommandActivity {
  const state = PROGRAM_TO_ACTIVITY_STATE[program.state];
  const outcome = state === "completed" && program.status_code !== undefined
    ? `Exited ${program.status_code}`
    : { running: "Running", waiting: "Waiting", refused: "Refused", failed: "Failed", interrupted: "Interrupted", completed: "Completed", unknown: "Outcome unavailable" }[state];
  return {
    id: `${program.id}:result`, group: "Running commands", headline_tier: 0, label: "Run command",
    subject: program.stop_code ?? part.title ?? "Recorded command", phase: "execute", state, outcome,
    status_code: program.status_code, execution_ids: [], spans: [],
  };
}

export function programActivityFacts(
  part: ToolPartView,
  program: CommandProgramReceipt,
  outcomeWasShown: boolean,
): readonly CommandActivity[] | undefined {
  const facts = program.activities;
  if (!facts?.length || !isCommandProgramStateUnsuccessful(program.state)) return facts;
  return outcomeWasShown || !facts.some(fact => status(fact) === "error")
    ? [...facts, programOutcome(part, program)] : facts;
}

/** Summarizes a program when no activity row was projected. */
export function commandActivityPart(part: ToolPartView): ToolPartView {
  if (part.commandActivity || !part.commandProgram) return part;
  const fact = programOutcome(part, part.commandProgram);
  return {
    ...part,
    commandActivity: {
      fact, calls: [part], members: [fact], receiptScopes: [receiptScope(part.commandProgram.id)],
    },
  };
}
