import { isCoordinatorInternalTool, shouldOmitToolPartFromTranscript } from "./tool-transcript-visibility.ts";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { at, keyAt } from "../../test/at.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import fixtures from "../fixtures/tool-messages.json";
import type { CommandActivity, CommandActivityStep, CommandProgramReceipt, Message } from "../../api/types.ts";
import {
  classifyToolKind,
  toolPartDisplayStatus,
  toolPartFromCall,
  toolCompletionLabel,
  toolSummaryFields,
} from "./tool-part-model.ts";
import {
  applyBackgroundProcessEvent,
  applyBackgroundProcessOutputs,
  refreshBackgroundProcessSnapshots,
  resetBackgroundProcessStoreForTests,
} from "./background-process-store.ts";
import { messagesToTranscriptItems } from "../transcript/projection/transcript-items.ts";
import type { ToolPartView } from "./tool-part-model.ts";

const f = fixtures as Record<string, Message>;

// The fixture file is the contract for these tests; a missing key is a broken
// fixture, not a case to assert on.
const msg = (name: string): Message => keyAt(f, name);
const firstToolCall = (message: Message) => at(message.tool_calls ?? [], 0);

describe("tool-part-model", () => {
  it("keeps yielded command/verify results running until the process exits", () => {
    resetBackgroundProcessStoreForTests();
    const yielded: Message = {
      id: "msg-tool",
      role: "tool",
      origin: "tool",
      authority: "none",
      trust_tier: "untrusted",
      content:
        '[command#1]\n{"running":true,"handle":"h-1","stages":[{"command":"./task test:short","exit_code":-1}],"waited_ms":30000}',
      tool_result: {
        content:
          '[command#1]\n{"running":true,"handle":"h-1","stages":[{"command":"./task test:short","exit_code":-1}],"waited_ms":30000}',
        outcome: "completed",
        process: { handle: "h-1", running: true },
      },
      created_at: "t",
    };
    const part = toolPartFromCall(
      {
        id: "tc-cmd",
        name: "command",
        args: { command: "./task test:short" },
      },
      yielded,
      "msg-asst",
    );
    expect(part.status).toBe("running");
    expect(part.process?.handle).toBe("h-1");
    expect(part.output).toContain('"running":true');
    expect(toolPartDisplayStatus(part, "s1")).toBe("running");

    applyBackgroundProcessEvent({
      session_id: "s1",
      process_id: "h-1",
      stream: "stdout",
      text: "ok\n",
      end_offset: 3,
      running: true,
    });
    expect(toolPartDisplayStatus(part, "s1")).toBe("running");

    applyBackgroundProcessEvent({
      session_id: "s1",
      process_id: "h-1",
      stream: "exit",
      end_offset: 3,
      running: false,
      exit_code: 0,
    });
    expect(toolPartDisplayStatus(part, "s1")).toBe("completed");

    // After hydrate drops the process, treat as finished.
    resetBackgroundProcessStoreForTests();
    applyBackgroundProcessOutputs("s1", []);
    expect(toolPartDisplayStatus(part, "s1")).toBe("completed");
  });

  it("classifies native tool names", () => {
    expect(classifyToolKind("read")).toBe("read");
    expect(classifyToolKind("write")).toBe("write");
    expect(classifyToolKind("command")).toBe("command");
    expect(classifyToolKind("pack_board")).toBe("generic");
    expect(classifyToolKind("task")).toBe("generic");
    expect(classifyToolKind("delegate_dispatch")).toBe("generic");
    expect(classifyToolKind("unknown_tool")).toBe("generic");
  });

  it("marks coordinator orchestration tools as internal to parent chat", () => {
    expect(isCoordinatorInternalTool("pack_board")).toBe(true);
    expect(isCoordinatorInternalTool("git_status")).toBe(true);
    expect(isCoordinatorInternalTool("update_progress")).toBe(true);
    expect(isCoordinatorInternalTool("read")).toBe(false);
  });

  it("hides orientation tools", () => {
    const chat = { verboseMode: true };
    expect(shouldOmitToolPartFromTranscript(undefined, "git_status", chat)).toBe(true);
    expect(shouldOmitToolPartFromTranscript(undefined, "find", chat)).toBe(false);
  });

  it("the summary title includes the count of additional array targets", () => {
    const part: ToolPartView = {
      id: "tc-stat",
      toolCallId: "tc-stat",
      assistantMessageId: "assistant-message",
      messageId: "m1",
      tool: "stat",
      kind: "generic",
      status: "completed",
      title: "stat",
      args: { paths: ["internal/foo.go", "internal/bar.go"] },
      output: "{}",
      error: null,
    };
    expect(toolSummaryFields(part).title).toBe("internal/foo.go +1 more");
  });

  it("projects typed lifecycle completion without reading result text", () => {
    const part = toolPartFromCall(
      { id: "tc-workflow", name: "workflow_advance", args: {} },
      {
        id: "msg-tool",
        role: "tool",
        origin: "tool",
        authority: "none",
        trust_tier: "untrusted",
        content: "completed",
        tool_result: {
          content: "completed",
          completion: { operation: "workflow_advance", state: "blocked" },
        },
        created_at: "t",
      },
      "msg-assistant",
    );
    expect(toolCompletionLabel(part)).toBe("workflow advance · blocked");
  });

  it("pairs tool call with tool result message", () => {
    const part = toolPartFromCall(
      firstToolCall(msg("assistantWithRead")),
      msg("toolReadResult"),
      msg("assistantWithRead").id,
    );
    expect(part.kind).toBe("read");
    expect(part.status).toBe("completed");
  });

  it("maps tool_result.outcome to part status", () => {
    const benignResultMsg: Message = {
      id: "msg-tool",
      role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
      content: '{"board_chars":0}',
      tool_result: {
        content: '{"board_chars":0}',
        outcome: "completed",
        codes: ["REPO_MAP_EMPTY"],
        ui_visibility: "benign",
      },
      created_at: new Date().toISOString(),
    };
    const benignCompleted = toolPartFromCall(
      {
        id: "tc-board",
        name: "pack_board",
        args: {},
      },
      benignResultMsg,
      "msg-asst",
    );
    expect(benignCompleted.status).toBe("completed");

    const rejected = toolPartFromCall(
      { id: "tc-read", name: "read", args: { path: "x" } },
      {
        id: "msg-tool",
        role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
        content: "Rejected: COORDINATOR_READ_OUTSIDE_SCOPE\nCode: COORDINATOR_READ_OUTSIDE_SCOPE",
        tool_result: {
          content: "Rejected: COORDINATOR_READ_OUTSIDE_SCOPE\nCode: COORDINATOR_READ_OUTSIDE_SCOPE",
          outcome: "rejected",
          codes: ["COORDINATOR_READ_OUTSIDE_SCOPE"],
          ui_visibility: "benign",
        },
        created_at: "t",
      },
      "msg-asst",
    );
    expect(rejected.status).toBe("error");

    // Where the text and the outcome disagree, the outcome decides.
    const disagreeing = (content: string, outcome: "completed" | "rejected") => toolPartFromCall(
      { id: "tc-read", name: "read", args: { path: "x" } },
      {
        id: "msg-tool",
        role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
        content,
        tool_result: { content, outcome },
        created_at: "t",
      },
      "msg-asst",
    );
    expect(disagreeing("Rejected: X\nCode: X", "completed").status).toBe("completed");
    expect(disagreeing("ok", "rejected").status).toBe("error");
  });

  it("uses invocation receipts as the result authority", () => {
    const result: Message = {
      id: "msg-tool",
      role: "tool",
      origin: "tool",
      authority: "none",
      trust_tier: "untrusted",
      content: "",
      tool_result: {
        content: "",
        outcome: "completed",
        invocation: {
          id: "inv-1",
          tool: "read",
          tool_call_id: "tc-read",
          contract_digest: "contract",
          args_digest: "args",
          owner: "filesystem",
          lifecycle: "read_only",
          reversibility: "reversible",
          evidence_policy: "result",
          recovery_policy: "none",
          status: "completed",
          invoked: true,
          evidence: { kind: "result", ref: "msg-tool" },
          started_at: "2026-08-13T00:00:00Z",
          settled_at: "2026-08-13T00:00:01Z",
        },
      },
      created_at: "2026-08-13T00:00:01Z",
    };
    const completed = toolPartFromCall(
      { id: "tc-read", name: "read", args: { path: "README.md" } },
      result,
      "msg-assistant",
    );
    expect(completed.status).toBe("completed");
    expect(completed.invocation?.owner).toBe("filesystem");

    if (result.tool_result?.invocation) {
      result.tool_result.invocation.status = "interrupted";
    }
    expect(
      toolPartFromCall(
        { id: "tc-read", name: "read", args: { path: "README.md" } },
        result,
        "msg-assistant",
      ).status,
    ).toBe("error");
  });

  it("builds transcript tool items from fixture sequence", () => {
    const items = messagesToTranscriptItems([
      msg("assistantWithRead"),
      msg("toolReadResult"),
      msg("assistantWithDelegate"),
      msg("toolDelegateResult"),
    ]);
    const tools = items.filter((i) => i.kind === "tool");
    expect(tools).toHaveLength(2);
    expect(tools.map((t) => t.part.tool)).toEqual(["read", "delegate_dispatch"]);
  });

  it("shows enqueued worker dispatch results stamped normal", () => {
    const result: Message = {
      id: "tr1",
      role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
      content: '{"job_id":"job-2","status":"enqueued"}',
      tool_result: {
        content: '{"job_id":"job-2","status":"enqueued"}',
        dispatch: { worker_id: "job-2" },
        outcome: "completed",
        codes: ["BANNER_TASK_QUEUED"],
        ui_visibility: "normal",
      },
      created_at: "t",
    };
    const chat = { verboseMode: false };
    expect(
      shouldOmitToolPartFromTranscript(result, "task", chat),
    ).toBe(false);
    expect(
      shouldOmitToolPartFromTranscript(result, "delegate_dispatch", chat),
    ).toBe(false);
  });

  it("waits for host activity before showing program tools in quiet chat", () => {
    const chat = { verboseMode: false };
    expect(shouldOmitToolPartFromTranscript(undefined, "read", chat)).toBe(
      true,
    );
    expect(shouldOmitToolPartFromTranscript(undefined, "task", chat)).toBe(false);
    expect(shouldOmitToolPartFromTranscript(undefined, "instruct_worker", chat)).toBe(false);
    for (const name of ["summarize", "command", "verify"]) {
      expect(shouldOmitToolPartFromTranscript(undefined, name, chat)).toBe(true);
      expect(shouldOmitToolPartFromTranscript(undefined, name, { ...chat, shownInFlight: true })).toBe(false);
    }
    expect(
      shouldOmitToolPartFromTranscript(undefined, "read", {
        verboseMode: true,
      }),
    ).toBe(false);
    expect(
      shouldOmitToolPartFromTranscript(
        { id: "t", role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const, content: "ok", created_at: "t" },
        "read",
        chat,
      ),
    ).toBe(false);
  });

  it("hides only benign rejects for tools that were never shown in-flight", () => {
    const chat = { verboseMode: false };
    const benignRejected: Message = {
      id: "tr-rej-benign",
      role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
      content: "Rejected: TOOL_ARGS_INVALID\nCode: TOOL_ARGS_INVALID",
      tool_result: {
        content: "Rejected: TOOL_ARGS_INVALID\nCode: TOOL_ARGS_INVALID",
        outcome: "rejected",
        codes: ["TOOL_ARGS_INVALID"],
        ui_visibility: "benign",
      },
      created_at: "t",
    };
    // Benign results hide for ordinary tools when verbose is off.
    expect(shouldOmitToolPartFromTranscript(benignRejected, "read", chat)).toBe(
      true,
    );
    expect(
      shouldOmitToolPartFromTranscript(benignRejected, "totally_fake_tool", chat),
    ).toBe(true);
    expect(
      shouldOmitToolPartFromTranscript(benignRejected, "read", {
        verboseMode: true,
      }),
    ).toBe(false);

    expect(shouldOmitToolPartFromTranscript(benignRejected, "instruct_worker", chat)).toBe(false);
    expect(shouldOmitToolPartFromTranscript(benignRejected, "summarize", chat)).toBe(true);
    expect(shouldOmitToolPartFromTranscript(benignRejected, "survey_repo", { ...chat, shownInFlight: true })).toBe(false);
    expect(shouldOmitToolPartFromTranscript(benignRejected, "task", chat)).toBe(
      false,
    );

    const benignCompletedDoomLoop: Message = {
      id: "tr-doom",
      role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
      content: "ok\n>>> Tool feedback\nCode: DOOM_LOOP_REPEAT_WARN",
      tool_result: {
        content: "ok\n>>> Tool feedback\nCode: DOOM_LOOP_REPEAT_WARN",
        outcome: "completed",
        codes: ["DOOM_LOOP_REPEAT_WARN"],
        ui_visibility: "benign",
      },
      created_at: "t",
    };
    expect(shouldOmitToolPartFromTranscript(benignCompletedDoomLoop, "summarize", chat)).toBe(true);
    expect(shouldOmitToolPartFromTranscript(benignCompletedDoomLoop, "survey_repo", { ...chat, shownInFlight: true })).toBe(false);
    // Non-long-running completed+benign still hides when verbose is off.
    expect(
      shouldOmitToolPartFromTranscript(benignCompletedDoomLoop, "read", chat),
    ).toBe(true);

    // A capture row needs no visibility rule of its own: the host stamps any
    // result carrying a visual `normal`, so it lands on the ordinary path. The
    // still itself is folded into this row rather than shown beside it.
    const captureWithVisual: Message = {
      id: "tr-capture-visual",
      role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
      content: "ok\n>>> Tool feedback\nCode: DOOM_LOOP_REPEAT_WARN",
      tool_result: {
        content: "ok\n>>> Tool feedback\nCode: DOOM_LOOP_REPEAT_WARN",
        outcome: "completed",
        codes: ["DOOM_LOOP_REPEAT_WARN"],
        ui_visibility: "normal",
        visual: {
          id: "art-1",
          mime: "image/png",
          store_ref: true,
          source: "capture",
          caption: "board",
        },
      },
      created_at: "t",
    };
    expect(
      shouldOmitToolPartFromTranscript(captureWithVisual, "capture_page", chat),
    ).toBe(false);

    // Normal visibility rejects stay on the transcript.
    const normalRejected: Message = {
      id: "tr-rej-normal",
      role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
      content: "Rejected: tool not available",
      tool_result: {
        content: "Rejected: tool not available",
        outcome: "rejected",
        ui_visibility: "normal",
      },
      created_at: "t",
    };
    expect(
      shouldOmitToolPartFromTranscript(normalRejected, "totally_fake_tool", chat),
    ).toBe(false);
    expect(shouldOmitToolPartFromTranscript(normalRejected, "read", chat)).toBe(
      false,
    );

    const errored: Message = {
      id: "tr-err",
      role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
      content: "file not found",
      tool_result: { content: "file not found", outcome: "error" },
      created_at: "t",
    };
    expect(shouldOmitToolPartFromTranscript(errored, "read", chat)).toBe(false);
  });

  it("hides host-stamped benign PROGRESS_MISSING write rejects when verbose is off", () => {
    const chat = { verboseMode: false };
    const rejected: Message = {
      id: "tr-pm",
      role: "tool", origin: "tool" as const, authority: "none" as const, trust_tier: "untrusted" as const,
      content:
        "Rejected: You called write but no session ## Progress checklist exists yet.\n\nCode: PROGRESS_MISSING",
      tool_result: {
        content:
          "Rejected: You called write but no session ## Progress checklist exists yet.\n\nCode: PROGRESS_MISSING",
        outcome: "rejected",
        codes: ["PROGRESS_MISSING"],
        ui_visibility: "benign",
      },
      created_at: "t",
    };
    expect(shouldOmitToolPartFromTranscript(rejected, "write", chat)).toBe(true);
    expect(shouldOmitToolPartFromTranscript(rejected, "edit", chat)).toBe(true);
    expect(
      shouldOmitToolPartFromTranscript(rejected, "replace_lines", chat),
    ).toBe(true);
    expect(
      shouldOmitToolPartFromTranscript(rejected, "write", {
        verboseMode: true,
      }),
    ).toBe(false);
    // Only host-stamped ui_visibility hides the row.
    const unstamped: Message = {
      ...rejected,
      id: "tr-pm-2",
      tool_result: {
        content: rejected.content,
        outcome: "rejected",
        codes: ["PROGRESS_MISSING"],
      },
    };
    expect(shouldOmitToolPartFromTranscript(unstamped, "write", chat)).toBe(
      false,
    );
  });
});

it("shows a background activity's observed process outcome rather than its launch status", () => {
 resetBackgroundProcessStoreForTests();
 const part:ToolPartView={id:"activity",toolCallId:"launch",assistantMessageId:"assistant",messageId:"result",tool:"command",kind:"command",status:"completed",process:{handle:"job",running:true},commandActivity:{fact:{id:"process",group:"Running programs", headline_tier: 1,phase:"execute",label:"Run process",subject:"helper",state:"completed",outcome:"Exited 0",execution_ids:[],spans:[]},members:[],calls:[],receiptScopes:[]}};
 expect(toolCompletionLabel(part,"activity-job")).toBe("Running");
 applyBackgroundProcessEvent({session_id:"activity-job",process_id:"job",stream:"exit",end_offset:0,running:false,exit_code:7,activity:{state:"failed",outcome:"Failed · exit 7"}});
 expect(toolCompletionLabel(part,"activity-job")).toBe("Failed · exit 7");
 expect(toolPartDisplayStatus(part,"activity-job")).toBe("error");
 part.status="error";part.commandActivity!.fact.outcome="Output read failed";
 expect(toolCompletionLabel(part,"activity-job")).toBe("Output read failed");
 resetBackgroundProcessStoreForTests();
 part.status="completed";applyBackgroundProcessOutputs("activity-job",[]);
 expect(toolCompletionLabel(part,"activity-job")).toBe("Completed");
 resetBackgroundProcessStoreForTests();
});

describe("folded counts on an activity's outcome", () => {
  const step = (id: string): CommandActivityStep => ({ id, command: id, count: 1, running: 0, waiting: 0, failed: 0, refused: 0, interrupted: 0, state: "completed", outcome: "Finished" });
  const call = (id: string): ToolPartView => ({ id, toolCallId: id, assistantMessageId: "assistant", messageId: id, tool: "command", kind: "command", status: "completed" });
  function activity(fact: Partial<CommandActivity>, extra: Partial<NonNullable<ToolPartView["commandActivity"]>> = {}, part: Partial<ToolPartView> = {}): ToolPartView {
    const recorded: CommandActivity = { id: "fact", group: "Reading files", headline_tier: 1, phase: "inspect", label: "Read source", subject: "source.rs", state: "completed", outcome: "Exited 0", execution_ids: [], spans: [], ...fact };
    return { ...call("row"), ...part, commandActivity: { fact: recorded, members: [recorded], calls: [call("a"), call("b"), call("c")], receiptScopes: [], ...extra } };
  }
  beforeEach(() => resetBackgroundProcessStoreForTests());

  it("follows the recorded outcome and its repetitions, however many calls folded", () => {
    expect(toolCompletionLabel(activity({ steps: [step("a"), step("b")] }))).toBe("Exited 0 · 2 steps");
    expect(toolCompletionLabel(activity({ outcome: "Finished", repetitions: 2, steps: [step("a"), step("b")] }))).toBe("Finished · 2 runs · 2 steps");
    expect(toolCompletionLabel(activity({ steps: [step("a")] }))).toBe("Exited 0");
  });

  it("follows a background job's observed outcome with its output reads", () => {
    const running = activity({ job_handle: "job", steps: [step("a"), step("b")] }, { outputReads: 3 });
    applyBackgroundProcessEvent({ session_id: "counts", process_id: "job", stream: "stdout", end_offset: 1, running: true });
    expect(toolCompletionLabel(running, "counts")).toBe("Running · 3 output reads");
    applyBackgroundProcessEvent({ session_id: "counts", process_id: "job", stream: "exit", end_offset: 1, running: false, exit_code: 0, activity: { state: "completed", outcome: "Completed · exit 0" } });
    expect(toolCompletionLabel(activity({ job_handle: "job" }, { outputReads: 1 }), "counts")).toBe("Completed · exit 0 · 1 output read");
  });

  it("marks an evicted command-activity job as completed once session background processes hydrate", () => {
    const running = activity({ job_handle: "evicted-job", state: "running" }, {}, { status: "running" });
    expect(toolPartDisplayStatus(running, "hydrated-sess")).toBe("running");
    applyBackgroundProcessOutputs("hydrated-sess", []);
    expect(toolPartDisplayStatus(running, "hydrated-sess")).toBe("completed");
  });

  it("keeps a new command-activity job running when its chat entry arrives before its start event in an already-hydrated session", async () => {
    // Session was hydrated before the new command began.
    applyBackgroundProcessOutputs("live-sess", []);

    // An in-flight read started BEFORE the new chat entry must also not mark it completed.
    let resolveInFlight!: (list: []) => void;
    const inFlightRead = refreshBackgroundProcessSnapshots(
      {
        listSessionBackgroundProcesses: () =>
          new Promise((resolve) => { resolveInFlight = resolve; }),
        getSessionBackgroundProcessOutput: async () => { throw new Error("unused"); },
      },
      "live-sess",
    );

    const fresh = activity({ job_handle: "fresh-job", state: "running" }, {}, { status: "running" });
    expect(toolPartDisplayStatus(fresh, "live-sess")).toBe("running");

    // Prior in-flight read finishes without fresh-job -> still running, never completed.
    resolveInFlight([]);
    await inFlightRead;
    expect(toolPartDisplayStatus(fresh, "live-sess")).toBe("running");

    // Start event arrives later -> still running throughout.
    applyBackgroundProcessEvent({
      session_id: "live-sess",
      process_id: "fresh-job",
      stream: "stdout",
      text: "started\n",
      end_offset: 8,
      running: true,
    });
    expect(toolPartDisplayStatus(fresh, "live-sess")).toBe("running");

    // A read that begins AFTER the command was observed omitting it settles it as completed.
    applyBackgroundProcessOutputs("live-sess", []);
    expect(toolPartDisplayStatus(fresh, "live-sess")).toBe("completed");
  });

  it("triggers one coalesced session read when old missing entries are first shown after loading so they finish without reconnect", async () => {
    const listSessionBackgroundProcesses = vi.fn(async () => []);
    setLycaonClientForTest(stubClient({ listSessionBackgroundProcesses }));
    try {
      // Load/hydrate session first (no active processes).
      applyBackgroundProcessOutputs("reloaded-sess", []);

      // Two old chat entries without processes are shown together after loading.
      const old1 = activity({ job_handle: "old-job-1", state: "running" }, {}, { status: "running" });
      const old2 = activity({ job_handle: "old-job-2", state: "running" }, {}, { status: "running" });
      expect(toolPartDisplayStatus(old1, "reloaded-sess")).toBe("running");
      expect(toolPartDisplayStatus(old2, "reloaded-sess")).toBe("running");

      // One coalesced read for the chat settles both entries as completed without any reconnect.
      await vi.waitFor(() => {
        expect(listSessionBackgroundProcesses).toHaveBeenCalledTimes(1);
        expect(listSessionBackgroundProcesses).toHaveBeenCalledWith("reloaded-sess");
        expect(toolPartDisplayStatus(old1, "reloaded-sess")).toBe("completed");
        expect(toolPartDisplayStatus(old2, "reloaded-sess")).toBe("completed");
      });
    } finally {
      setLycaonClientForTest(null);
    }
  });

  it("presents generic command outcomes without losing specific exit details", () => {
    expect(toolCompletionLabel(activity({ state: "failed", outcome: "Failed" }))).toBe("Did not complete");
    expect(toolCompletionLabel(activity({ state: "refused", outcome: "Refused" }))).toBe("Declined");
    expect(toolCompletionLabel(activity({ state: "failed", outcome: "Exited 1" }))).toBe("Exited 1");
  });

  it("follows the launch's own process outcome", () => {
    applyBackgroundProcessOutputs("counts", []);
    expect(toolCompletionLabel(activity({ steps: [step("a"), step("b")] }, {}, { process: { handle: "launch", running: true } }), "counts")).toBe("Completed · 2 steps");
  });
});


it("uses explicit program state for a result with an empty output body", () => {
 for (const state of ["running","waiting","completed","failed","rejected","interrupted"] as const) {
  const result:Message={id:"result",role:"tool",origin:"tool",authority:"none",trust_tier:"untrusted",content:"",created_at:"2026-10-30T10:00:00Z",tool_result:{tool:"command",content:"",command_program:{id:"program",state} as CommandProgramReceipt}};
  const part=toolPartFromCall({id:"call",name:"command",args:{}},result,"assistant");
  expect(part.status).toBe(state==="running"||state==="waiting"?"running":state==="completed"?"completed":"error");
 }
});

it("takes a settled python part's status from its action descriptor so row and group agree", () => {
  const call = {
    id: "py-call-1",
    name: "python",
    args: { code: "raise RuntimeError('boom')", purpose: "Compute summary metrics for Q4" },
    action: {
      label: "Compute summary metrics for Q4",
      status: "running" as const,
      ran: { text: "raise RuntimeError('boom')", noun: "target" as const },
      facts: [],
      row: [],
      links: [],
    },
  };
  const running = toolPartFromCall(call, undefined, "asst-1");
  expect(running.status).toBe("running");
  expect(running.action?.label).toBe("Compute summary metrics for Q4");

  const failedResult: Message = {
    id: "py-res-1",
    role: "tool",
    origin: "tool",
    authority: "none",
    trust_tier: "untrusted",
    content: '{"exit_code":1}',
    created_at: "2026-12-03T10:00:00Z",
    tool_result: {
      tool: "python",
      tool_call_id: "py-call-1",
      content: '{"exit_code":1}',
      outcome: "completed",
      invocation: {
        id: "inv-1",
        tool: "python",
        tool_call_id: "py-call-1",
        contract_digest: "c",
        args_digest: "a",
        owner: "portable_python",
        lifecycle: "effect_attempt",
        reversibility: "reversible",
        evidence_policy: "attempt",
        recovery_policy: "none",
        status: "completed",
        invoked: true,
        evidence: { kind: "structured" },
        started_at: "2026-12-03T10:00:00Z",
      },
      action: {
        label: "Compute summary metrics for Q4",
        status: "error",
        ran: { text: "raise RuntimeError('boom')", noun: "target" },
        facts: [
          { kind: "result", outcome: "failed", exit_code: 1 },
          { kind: "changed", files: 2 },
        ],
        row: ["result", "changed"],
        links: [],
      },
    },
  };
  const failedPart = toolPartFromCall(call, failedResult, "asst-1");
  expect(failedPart.status).toBe("error");
  expect(failedPart.action?.label).toBe("Compute summary metrics for Q4");

  const doneResult: Message = {
    ...failedResult,
    tool_result: {
      ...failedResult.tool_result!,
      action: {
        ...failedResult.tool_result!.action!,
        status: "done",
        facts: [{ kind: "result", outcome: "passed", exit_code: 0 }],
        row: ["result"],
      },
    },
  };
  const donePart = toolPartFromCall(call, doneResult, "asst-1");
  expect(donePart.status).toBe("completed");
});
