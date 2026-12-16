import { describe, expect, it } from "vitest";
import type { ActivityEvent, Message } from "../../api/types.ts";
import { resolveThinkingActivityLabel, selectThinkingActivityCandidate } from "./thinking-activity-label.ts";
import {
  filterForegroundCandidateActivities,
  formatIndexingCredentialsActivity,
  formatPreparingContextActivity,
  terminalWaitDeliveryLabel,
  waitLeaseForCall,
  hasImmediateWaitTransition,
  isPendingWaitPart,
  resolveBlockingHostPhaseLabel,
} from "./wait-target-activity.ts";

const TERMINAL_WAIT_DELIVERY_LABEL = "Command finished · waiting for result delivery";

describe("wait-target-activity", () => {
  it("uses host delivery phases for the exact call and session", () => {
    const lease: ActivityEvent = {
      activity_id: "lease", session_id: "s1", kind: "awaiting_wake", status: "active",
      role: "coordinator", seq: 1, epoch: "epoch-1", started_at: "t", tool_call_id: "call-1", tool_name: "wait",
      wait_handles: ["h1"], wait_delivery: "waiting", wait_triggers: ["process_done"],
    };
    expect(waitLeaseForCall([lease], "call-2")).toBeUndefined();
    expect(terminalWaitDeliveryLabel(lease)).toBeUndefined();
    const pending: ActivityEvent = { ...lease, wait_delivery: "report_pending" };
    expect(terminalWaitDeliveryLabel(waitLeaseForCall([pending], "call-1"))).toBe(TERMINAL_WAIT_DELIVERY_LABEL);
    expect(hasImmediateWaitTransition("other", [pending])).toBe(false);
    expect(hasImmediateWaitTransition("s1", [pending])).toBe(true);
    expect(terminalWaitDeliveryLabel({ ...pending, wait_delivery: "delivering" })).toBe(TERMINAL_WAIT_DELIVERY_LABEL);
    expect(waitLeaseForCall([{ ...pending, status: "done" }], "call-1")).toBeUndefined();
  });

  it("prioritizes blocking host phases over pending wait delivery and returns on completion", () => {
    const messages: Message[] = [
      { id: "u1", role: "user", origin: "user", authority: "user", trust_tier: "trusted", content: "run", created_at: "t" },
      {
        id: "a1",
        role: "assistant",
        origin: "model",
        authority: "none",
        trust_tier: "trusted",
        content: "",
        created_at: "t",
        tool_calls: [{ id: "wait-1", name: "wait", args: { conditions: [{ kind: "process_done", handles: ["h1"] }] } }],
      },
    ];
    const waitRunning: ActivityEvent = {
      activity_id: "act-wait",
      session_id: "s1",
      kind: "awaiting_wake",
      wait_delivery: "report_pending",
      wait_triggers: ["process_done"],
      status: "active",
      role: "coordinator",
      seq: 2,
      epoch: "epoch-1",
      started_at: "2026-11-23T17:01:24Z",
      tool_name: "wait",
      tool_call_id: "wait-1",
    };
    const indexing: ActivityEvent = {
      activity_id: "act-cred",
      session_id: "s1",
      kind: "indexing_credentials",
      status: "active",
      role: "coordinator",
      seq: 1,
      epoch: "epoch-1",
      started_at: "2026-11-23T17:01:20Z",
      indexing: { root_id: "r1", root_label: "web_app", directories_visited: 12, credential_files_read: 1 },
    };

    expect(hasImmediateWaitTransition("s1", [waitRunning])).toBe(true);
    expect(resolveThinkingActivityLabel({ sessionId: "s1", messages, activities: [waitRunning, indexing] }))
      .toBe("Checking credential files in web_app · 12 folders · 1 file...");
    expect(resolveBlockingHostPhaseLabel([waitRunning, indexing], "s1"))
      .toBe("Checking credential files in web_app · 12 folders · 1 file");

    expect(
      resolveThinkingActivityLabel({
        sessionId: "s1",
        messages,
        activities: [waitRunning, { ...indexing, status: "done" }],
      }),
    ).toBe(`${TERMINAL_WAIT_DELIVERY_LABEL}...`);

    expect(isPendingWaitPart({ tool: "wait", toolCallId: "wait-1", status: "completed", completion: { operation: "wait", state: "parked" } }, [
      { ...waitRunning, kind: "awaiting_wake" },
    ])).toBe(true);
    expect(isPendingWaitPart({ tool: "wait", toolCallId: "wait-1", status: "completed", completion: null }, [waitRunning])).toBe(false);
  });

  const lease = (id: string, seq: number, extra: Partial<ActivityEvent> = {}): ActivityEvent => ({
    activity_id: id, session_id: "s1", kind: "preparing_context", status: "active",
    role: "coordinator", seq, epoch: "epoch-1", started_at: "t", ...extra,
  });
  const indexing = (rootId: string, dirs: number) => ({
    root_id: rootId, root_label: rootId, directories_visited: dirs, credential_files_read: 0,
  });

  it("keeps only foreground leases of the session, newest host edge first", () => {
    const prep = lease("prep", 1, { local_phase: "policy_binding" });
    const utility = lease("utility", 4, { kind: "indexing_credentials", role: "utility", indexing: indexing("r1", 50) });
    const background = lease("background", 5, { kind: "indexing_credentials", role: "background", indexing: indexing("r1", 60) });
    const fgIndexing = lease("fg-indexing", 3, { kind: "indexing_credentials", local_phase: "credential_wait", indexing: indexing("r1", 12) });
    const otherSession = lease("other", 6, { session_id: "s2" });
    const closed = lease("closed", 7, { status: "done" });
    const worker = lease("worker", 2, { role: "worker" });

    const pool = [prep, utility, background, fgIndexing, otherSession, closed, worker];
    expect(filterForegroundCandidateActivities(pool, "s1").map((a) => a.activity_id))
      .toEqual(["fg-indexing", "worker", "prep"]);

    // Secondary leases alone neither block nor replace the prompt-starting label.
    expect(resolveBlockingHostPhaseLabel([utility, background], "s1")).toBeUndefined();
    expect(hasImmediateWaitTransition("s1", [utility, background])).toBe(false);
    expect(selectThinkingActivityCandidate({ activities: [utility, background], promptStarting: true }).source)
      .toBe("prompt_starting");

    // A foreground credential wait outranks the preparing lease and secondary waits.
    expect(resolveBlockingHostPhaseLabel([prep, utility, fgIndexing], "s1"))
      .toBe(formatIndexingCredentialsActivity(fgIndexing));
    expect(hasImmediateWaitTransition("s1", [prep, fgIndexing])).toBe(true);
  });

  it("counts extra roots and presents the stalled flag of a local phase", () => {
    const rootA = lease("root-a", 2, { kind: "indexing_credentials", indexing: indexing("r1", 40) });
    const rootB = lease("root-b", 1, { kind: "indexing_credentials", indexing: indexing("r2", 5) });
    for (const order of [[rootA, rootB], [rootB, rootA]]) {
      expect(resolveBlockingHostPhaseLabel(order, "s1")).toBe(formatIndexingCredentialsActivity(rootA, 1));
    }

    const stalled = lease("prep", 1, { local_phase: "policy_binding", stalled: true });
    const recovered = { ...stalled, seq: 2, stalled: false };
    expect(resolveBlockingHostPhaseLabel([stalled], "s1")).toBe(formatPreparingContextActivity(stalled));
    expect(formatPreparingContextActivity(stalled)).not.toBe(formatPreparingContextActivity(recovered));
    expect(selectThinkingActivityCandidate({ activities: [stalled] }).weight)
      .toBeGreaterThan(selectThinkingActivityCandidate({ activities: [recovered] }).weight);
    expect(formatPreparingContextActivity({ ...recovered, local_phase: "outbound_gate" }))
      .not.toBe(formatPreparingContextActivity(recovered));
  });
});
