import { describe, expect, it } from "vitest";
import type { ActivityEvent, Message } from "../../api/types.ts";
import { resolveThinkingActivityLabel, selectThinkingActivityCandidate } from "./thinking-activity-label.ts";
import {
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

  it("ranks only active foreground dependencies and excludes secondary utility waits", () => {
    const fgPrep: ActivityEvent = {
      activity_id: "fg-prep",
      session_id: "s1",
      kind: "preparing_context",
      status: "active",
      started_at: "2026-12-14T22:00:00Z",
      turn_id: "turn-1",
      attempt_id: "attempt-1",
      call_id: "call-coord",
      role: "coordinator",
      local_phase: "policy_binding",
    };
    const titleUtilityWait: ActivityEvent = {
      activity_id: "util-cred",
      session_id: "s1",
      kind: "indexing_credentials",
      status: "active",
      started_at: "2026-12-14T22:00:05Z",
      call_id: "call-title",
      role: "utility",
      local_phase: "credential_wait",
      indexing: {
        root_id: "r1",
        root_label: "web_app",
        directories_visited: 50,
        credential_files_read: 2,
        step_reason: "cold_admit",
        step_sequence: 1,
        cumulative_directories_visited: 50,
        cumulative_credential_files_read: 2,
      },
    };
    const warmSeedWait: ActivityEvent = {
      ...titleUtilityWait,
      activity_id: "bg-cred",
      role: "background",
    };

    const secondary: ActivityEvent[] = [
      titleUtilityWait, warmSeedWait,
      { ...fgPrep, activity_id: "utility-prep", role: "utility", stalled: true },
    ];
    expect(resolveBlockingHostPhaseLabel(secondary, "s1")).toBeUndefined();
    expect(selectThinkingActivityCandidate({ activities: secondary, promptStarting: true }).source)
      .toBe("prompt_starting");
    expect(selectThinkingActivityCandidate({ activities: [titleUtilityWait, warmSeedWait] }))
      .toEqual(selectThinkingActivityCandidate({ activities: [] }));

    // Secondary utility and warm-seed waits must never mask the active foreground coordinator phase.
    expect(resolveBlockingHostPhaseLabel([fgPrep, titleUtilityWait, warmSeedWait], "s1"))
      .toBe("Loading policy rules");
    expect(resolveThinkingActivityLabel({ sessionId: "s1", messages: [], activities: [fgPrep, titleUtilityWait, warmSeedWait] }))
      .toBe("Loading policy rules...");
    expect(hasImmediateWaitTransition("s1", [titleUtilityWait, warmSeedWait])).toBe(false);

    // When the coordinator independently joins credential indexing, the foreground child wins.
    const fgCred: ActivityEvent = {
      activity_id: "fg-cred",
      session_id: "s1",
      kind: "indexing_credentials",
      status: "active",
      started_at: "2026-12-14T22:00:06Z",
      turn_id: "turn-1",
      attempt_id: "attempt-1",
      call_id: "call-coord",
      role: "coordinator",
      local_phase: "credential_wait",
      indexing: {
        root_id: "r1",
        root_label: "web_app",
        directories_visited: 12,
        credential_files_read: 1,
        step_reason: "coverage_repair",
        step_sequence: 3,
        cumulative_directories_visited: 120,
        cumulative_credential_files_read: 4,
      },
    };
    expect(resolveBlockingHostPhaseLabel([fgPrep, titleUtilityWait, fgCred], "s1"))
      .toBe("Repairing credential coverage in web_app · 120 folders · 4 files");
    expect(resolveThinkingActivityLabel({ sessionId: "s1", messages: [], activities: [fgPrep, titleUtilityWait, fgCred] }))
      .toBe("Repairing credential coverage in web_app · 120 folders · 4 files...");

    // A delayed heartbeat keeps the original lease start and cannot revive a prior attempt.
    const retry: ActivityEvent = {
      ...fgPrep, activity_id: "retry", attempt_id: "attempt-2", started_at: "2026-12-14T22:00:06.1234Z",
    };
    // The older lease sorts first by ID, but started one microsecond earlier.
    const delayed = {
      ...fgCred, started_at: "2026-12-14T14:00:06.123399-08:00",
      indexing: { ...fgCred.indexing!, step_sequence: 10 },
    };
    const retried = [retry, titleUtilityWait, delayed];
    expect(resolveBlockingHostPhaseLabel(retried, "s1")).toBe("Loading policy rules");
    expect(resolveThinkingActivityLabel({ activities: retried })).toBe("Loading policy rules...");
    expect(hasImmediateWaitTransition("s1", retried)).toBe(false);
  });

  it("handles two simultaneous roots, stalled local phases, same-phase recovery, and legacy payloads", () => {
    const rootA: ActivityEvent = {
      activity_id: "fg-cred-a",
      session_id: "s1",
      kind: "indexing_credentials",
      status: "active",
      started_at: "2026-12-14T22:00:01Z",
      attempt_id: "attempt-2",
      role: "coordinator",
      indexing: {
        root_id: "r1",
        root_label: "alpha",
        directories_visited: 10,
        credential_files_read: 1,
        step_sequence: 2,
        cumulative_directories_visited: 40,
        cumulative_credential_files_read: 2,
      },
    };
    const rootB: ActivityEvent = {
      activity_id: "fg-cred-b",
      session_id: "s1",
      kind: "indexing_credentials",
      status: "active",
      started_at: "2026-12-14T22:00:02Z",
      attempt_id: "attempt-2",
      role: "coordinator",
      indexing: {
        root_id: "r2",
        root_label: "beta",
        directories_visited: 5,
        credential_files_read: 0,
        step_sequence: 1,
        cumulative_directories_visited: 5,
        cumulative_credential_files_read: 0,
      },
    };
    expect(resolveBlockingHostPhaseLabel([rootA, rootB], "s1"))
      .toBe("Checking credential files in alpha (+1 more) · 40 folders · 2 files");

    expect(resolveThinkingActivityLabel({ activities: [rootB, rootA] }))
      .toBe("Checking credential files in alpha (+1 more) · 40 folders · 2 files...");

    // Stalled local preparation child -> recovery clears stalled -> outbound_gate stays separate from provider transport.
    const stalledPolicy: ActivityEvent = {
      activity_id: "fg-prep-2",
      session_id: "s1",
      kind: "preparing_context",
      status: "active",
      started_at: "2026-12-14T22:00:00Z",
      attempt_id: "attempt-2",
      role: "coordinator",
      local_phase: "policy_binding",
      stalled: true,
    };
    expect(resolveBlockingHostPhaseLabel([stalledPolicy], "s1")).toBe("Loading policy rules · stalled");
    expect(resolveBlockingHostPhaseLabel([{ ...stalledPolicy, stalled: false }], "s1")).toBe("Loading policy rules");
    expect(resolveBlockingHostPhaseLabel([{ ...stalledPolicy, local_phase: "outbound_gate", stalled: false }], "s1"))
      .toBe("Preparing model request");

    // Legacy unattributed payload works as session-level information and yields to foreground child.
    const legacyIndexing: ActivityEvent = {
      activity_id: "legacy-cred",
      session_id: "s1",
      kind: "indexing_credentials",
      status: "active",
      started_at: "2026-12-14T22:00:09Z",
      indexing: { root_id: "r-old", root_label: "legacy_app", directories_visited: 7, credential_files_read: 1 },
    };
    expect(resolveBlockingHostPhaseLabel([legacyIndexing], "s1"))
      .toBe("Checking credential files in legacy_app · 7 folders · 1 file");
    expect(resolveBlockingHostPhaseLabel([stalledPolicy, legacyIndexing], "s1"))
      .toBe("Loading policy rules · stalled");
    const legacyParent: ActivityEvent = {
      activity_id: "legacy-parent", session_id: "s1", kind: "preparing_context", status: "active",
      started_at: "2026-12-14T22:00:10Z", stalled: true,
    };
    const current = [{ ...stalledPolicy, stalled: false }, legacyParent, legacyIndexing];
    expect(resolveThinkingActivityLabel({ activities: current })).toBe("Loading policy rules...");
    expect(hasImmediateWaitTransition("s1", current)).toBe(false);
    expect(hasImmediateWaitTransition("s1", [legacyIndexing])).toBe(true);
    expect(resolveThinkingActivityLabel({ activities: [legacyParent, legacyIndexing, rootA] }))
      .toBe("Checking credential files in alpha · 40 folders · 2 files...");
  });
});
