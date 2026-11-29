import { afterEach, describe, expect, it } from "vitest";
import type { ActivityEvent, Message } from "../../api/types.ts";
import {
  applyBackgroundProcessEvent,
  resetBackgroundProcessStoreForTests,
} from "../tool/background-process-store.ts";
import { resolveThinkingActivityLabel } from "./thinking-activity-label.ts";
import {
  TERMINAL_WAIT_DELIVERY_LABEL,
  terminalWaitDeliveryLabel,
  waitLeaseForCall,
  hasImmediateWaitTransition,
  isPendingWaitPart,
  resolveBlockingHostPhaseLabel,
  resolveLiveProcessCardPresentation,
} from "./wait-target-activity.ts";

afterEach(() => resetBackgroundProcessStoreForTests());

describe("wait-target-activity", () => {
  it("uses host delivery phases for the exact call and session", () => {
    const lease: ActivityEvent = {
      activity_id: "lease", session_id: "s1", kind: "awaiting_wake", status: "active",
      started_at: "t", tool_call_id: "call-1", tool_name: "wait",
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
      started_at: "2026-11-23T17:01:24Z",
      tool_name: "wait",
      tool_call_id: "wait-1",
    };
    const indexing: ActivityEvent = {
      activity_id: "act-cred",
      session_id: "s1",
      kind: "indexing_credentials",
      status: "active",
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

  it("resolves live background command card outcomes across exit codes and cancellation reasons", () => {
    const runningCard = {
      label: "Run command",
      status: "running" as const,
      ran: { text: "make build", noun: "command" as const },
      facts: [],
      row: [],
      links: [],
    };
    applyBackgroundProcessEvent({ session_id: "s1", process_id: "p1", stream: "exit", end_offset: 0, running: false, exit_code: 2 });
    expect(resolveLiveProcessCardPresentation("s1", "p1", runningCard)).toEqual({
      status: "error",
      outcome: "Failed · exit 2",
    });

    applyBackgroundProcessEvent({
      session_id: "s1",
      process_id: "p2",
      stream: "exit",
      end_offset: 0,
      running: false,
      termination_reason: "stopped_by_user",
    });
    expect(resolveLiveProcessCardPresentation("s1", "p2", runningCard)).toEqual({
      status: "completed",
      outcome: "Stopped by you",
    });

    applyBackgroundProcessEvent({
      session_id: "s1",
      process_id: "p3",
      stream: "exit",
      end_offset: 0,
      running: false,
      termination_reason: "timed_out",
    });
    expect(resolveLiveProcessCardPresentation("s1", "p3", runningCard)).toEqual({
      status: "error",
      outcome: "Timed out",
    });
  });
});
