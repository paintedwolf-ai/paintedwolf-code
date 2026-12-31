import { describe, expect, it, vi } from "vitest";
import type { AttentionRow } from "../api/types.ts";
import type { DenNotification, EnsureNotificationPermissionResult } from "../platform/desktop/notifications.ts";
import type { DenNotificationPrefs } from "../../shared/app-state-types.ts";
import { createNotificationService, MEANINGFUL_RUN_MS, NOTIFICATION_PRODUCT_TITLE, type NotificationServiceDeps } from "./notification-service.ts";

function row(id: string, reason: AttentionRow["reason"], since = "2026-10-18T00:00:00Z"): AttentionRow {
  return { session_id: id, project_id: `project-${id}`, title: `Chat ${id}`, reason, since_at: since,
    class: reason === "turn_finished" ? "finished" : reason === "turn_running" ? "running" : reason === "turn_error" ? "error" : "needs_you" };
}
function setup(overrides: Partial<NotificationServiceDeps> = {}) {
  const sends: DenNotification[] = [];
  const cancel = vi.fn(async (_: readonly string[]) => {});
  const deps: NotificationServiceDeps = {
    isFocused: () => false, prefs: () => ({}), connection: () => "engine-1",
    finishedRun: async r => ({ activeMs: MEANINGFUL_RUN_MS + 1, identity: `turn-${r.session_id}-${r.since_at}` }),
    send: async n => { sends.push(n); }, cancel,
    ensurePermission: async () => "granted", onPermissionResult: () => {}, ...overrides,
  };
  return { svc: createNotificationService(deps), sends, cancel, deps };
}
function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>(done => { resolve = done; });
  return { promise, resolve };
}

describe("device-wide chat notifications", () => {
  it("seeds only the first loaded snapshot and emits background completion and input across projects", async () => {
    const { svc, sends } = setup();
    svc.observe([], false);
    svc.observe([row("old", "turn_finished")]);
    svc.observe([row("old", "turn_finished"), row("background", "turn_finished"), row("other", "ask"), row("approval", "checkpoint")]);
    await vi.waitFor(() => expect(sends).toHaveLength(3));
    expect(sends).toContainEqual({ title: NOTIFICATION_PRODUCT_TITLE, body: "Finished — Chat background", sessionId: "background" });
    expect(sends.map(n => n.body)).toContain("Needs your input — Chat other");
    expect(sends.map(n => n.body)).toContain("Needs your approval — Chat approval");
  });

  it("does not notify for short, missing or unidentified runs", async () => {
    const read = vi.fn(async (r: AttentionRow) => r.session_id === "missing" ? undefined : ({ activeMs: r.session_id === "short" ? 100 : 5000, identity: r.session_id === "unknown" ? "" : "turn-1" }));
    const { svc, sends } = setup({ finishedRun: read });
    svc.observe([]);
    svc.observe([row("short", "turn_finished"), row("missing", "turn_finished"), row("unknown", "turn_finished")]);
    await vi.waitFor(() => expect(read).toHaveBeenCalledTimes(3));
    expect(sends).toHaveLength(0);
  });

  it("deduplicates replay and metadata changes but permits a new ask identity", async () => {
    const { svc, sends } = setup();
    svc.observe([]);
    const first = row("s1", "ask");
    svc.observe([first]);
    await vi.waitFor(() => expect(sends).toHaveLength(1));
    svc.observe([{ ...first, title: "Renamed" }]);
    svc.observe([{ ...first, title: "Renamed" }]);
    await Promise.resolve();
    expect(sends).toHaveLength(1);
    svc.observe([row("s1", "ask", "2026-10-18T00:01:00Z")]);
    await vi.waitFor(() => expect(sends).toHaveLength(2));
  });

  it("retains the meaningful-turn identity independently of row timestamp when a finished row is republished", async () => {
    let hostIdentity = "settled-turn-1";
    const ensurePermission = vi.fn(async (): Promise<EnsureNotificationPermissionResult> => "granted");
    const finishedRun = vi.fn(async () => ({ activeMs: 5000, identity: hostIdentity }));
    const { svc, sends, cancel } = setup({ ensurePermission, finishedRun });
    svc.observe([]);
    svc.observe([{ ...row("s1", "turn_finished", "2026-10-18T00:00:00Z"), title: "turn-one" }]);
    await vi.waitFor(() => expect(sends).toHaveLength(1));

    // Withdraw and republish with a different row since_at while keeping the
    // same host turn identity; let the per-session tail drain unaborted so a
    // broken seen guard or since_at-based key would emit a duplicate.
    svc.observe([]);
    svc.observe([{ ...row("s1", "turn_finished", "2026-10-18T00:05:00Z"), title: "turn-one-replay" }]);
    await vi.waitFor(() => expect(finishedRun).toHaveBeenCalledTimes(2));
    await new Promise(resolve => setTimeout(resolve, 0));
    expect(sends).toHaveLength(1);
    expect(ensurePermission).toHaveBeenCalledTimes(1);
    expect(cancel).toHaveBeenCalledTimes(1);

    // Withdraw and publish a fresh host turn identity while holding the same
    // row since_at; this acts as both a per-session queue barrier and a
    // contrast proving Finished keys on host identity rather than since_at.
    hostIdentity = "settled-turn-2";
    svc.observe([]);
    svc.observe([{ ...row("s1", "turn_finished", "2026-10-18T00:05:00Z"), title: "turn-two" }]);
    await vi.waitFor(() => expect(sends).toHaveLength(2));
    expect(finishedRun).toHaveBeenCalledTimes(3);
    expect(ensurePermission).toHaveBeenCalledTimes(2);
    expect(cancel).toHaveBeenCalledTimes(2);
    expect(sends.map(n => n.sessionId)).toEqual(["s1", "s1"]);
    expect(sends[0]?.body).toContain("turn-one");
    expect(sends[1]?.body).toContain("turn-two");
  });

  it.each([
    { name: "delivered send", permission: "granted" as const, sendResult: "delivered", expectedSends: 2 },
    { name: "inhibited send", permission: "granted" as const, sendResult: "inhibited", expectedSends: 2 },
    { name: "skipped send", permission: "granted" as const, sendResult: "skipped", expectedSends: 2 },
    { name: "rejected send adapter", permission: "granted" as const, sendResult: "reject", expectedSends: 2 },
    { name: "denied permission", permission: "denied" as const, sendResult: "delivered", expectedSends: 1 },
    { name: "unavailable permission", permission: "unavailable" as const, sendResult: "delivered", expectedSends: 1 },
    { name: "rejected permission adapter", permission: "reject" as const, sendResult: "delivered", expectedSends: 1 },
  ])("does not retry the same observed transition after $name once settled", async ({ permission, sendResult, expectedSends }) => {
    const firstSettled = deferred<void>();
    let permissionCalls = 0;
    let sendCalls = 0;
    const ensurePermission = vi.fn(async (): Promise<EnsureNotificationPermissionResult> => {
      permissionCalls += 1;
      if (permissionCalls === 1) {
        if (permission === "reject") {
          firstSettled.resolve();
          throw new Error("permission adapter failed");
        }
        if (permission !== "granted") firstSettled.resolve();
        return permission;
      }
      return "granted";
    });
    const { svc, sends, cancel } = setup({
      ensurePermission,
      send: async (n) => {
        sendCalls += 1;
        sends.push(n);
        if (sendCalls === 1) {
          firstSettled.resolve();
          if (sendResult === "reject") throw new Error("send adapter failed");
          return sendResult;
        }
        return "delivered";
      },
    });

    const first = { ...row("s1", "ask", "2026-10-18T00:00:00Z"), title: "initial-ask" };
    svc.observe([]);
    svc.observe([first]);
    await firstSettled.promise;
    await new Promise(resolve => setTimeout(resolve, 0));

    // Withdraw and re-observe the same transition, letting the queued cancel
    // and re-observed emit drain unaborted before driving a distinct barrier.
    svc.observe([]);
    svc.observe([first]);
    await vi.waitFor(() => expect(cancel).toHaveBeenCalledTimes(1));
    await new Promise(resolve => setTimeout(resolve, 0));

    svc.observe([{ ...row("s1", "checkpoint", "2026-10-18T00:01:00Z"), title: "barrier-checkpoint" }]);
    await vi.waitFor(() => expect(sends).toHaveLength(expectedSends));
    expect(ensurePermission).toHaveBeenCalledTimes(2);
    expect(sends.at(-1)?.sessionId).toBe("s1");
    expect(sends.at(-1)?.body).toContain("barrier-checkpoint");
  });

  it("allows reappearance after early suppression before a transition is recorded", async () => {
    let focused = true;
    const ensurePermission = vi.fn(async (): Promise<EnsureNotificationPermissionResult> => "granted");
    const { svc, sends, cancel } = setup({ isFocused: () => focused, ensurePermission });

    const ask = { ...row("s1", "ask", "2026-10-18T00:00:00Z"), title: "eligible-reappearance" };
    svc.observe([]);
    svc.observe([ask]);
    await new Promise(resolve => setTimeout(resolve, 0));
    expect(ensurePermission).not.toHaveBeenCalled();

    svc.observe([]);
    await vi.waitFor(() => expect(cancel).toHaveBeenCalledTimes(1));
    focused = false;
    svc.observe([ask]);

    await vi.waitFor(() => expect(sends).toHaveLength(1));
    expect(sends[0]?.sessionId).toBe("s1");
    expect(sends[0]?.body).toContain("eligible-reappearance");
    expect(ensurePermission).toHaveBeenCalledTimes(1);
  });

  it("allows reappearance when focus suppresses delivery during permission request", async () => {
    let focused = false;
    const firstPermission = deferred<EnsureNotificationPermissionResult>();
    let calls = 0;
    const ensurePermission = vi.fn(async (): Promise<EnsureNotificationPermissionResult> => {
      calls += 1;
      return calls === 1 ? firstPermission.promise : "granted";
    });
    const { svc, sends, cancel } = setup({ isFocused: () => focused, ensurePermission });

    const ask = { ...row("s1", "ask", "2026-10-18T00:00:00Z"), title: "mid-permission-reappearance" };
    svc.observe([]);
    svc.observe([ask]);
    await vi.waitFor(() => expect(ensurePermission).toHaveBeenCalledTimes(1));

    // Focus arrives before permission resolves, suppressing delivery just like pre-permission focus.
    focused = true;
    firstPermission.resolve("granted");
    await new Promise(resolve => setTimeout(resolve, 0));
    expect(sends).toHaveLength(0);

    // After withdrawal and unfocusing, reappearance must still notify.
    svc.observe([]);
    await vi.waitFor(() => expect(cancel).toHaveBeenCalledTimes(1));
    focused = false;
    svc.observe([ask]);

    await vi.waitFor(() => expect(sends).toHaveLength(1));
    expect(sends[0]?.sessionId).toBe("s1");
    expect(sends[0]?.body).toContain("mid-permission-reappearance");
  });

  it("drops all classes while focused and honors enabled and per-class preferences", async () => {
    let prefs: DenNotificationPrefs = { enabled: false };
    let focused = false;
    const { svc, sends, deps } = setup({ prefs: () => prefs, isFocused: () => focused });
    svc.observe([]);
    svc.observe([row("disabled", "ask")]);
    await Promise.resolve();
    prefs = { needsYou: false, needsApproval: true, finished: false };
    svc.observe([row("ask", "ask"), row("finish", "turn_finished"), row("approval", "checkpoint")]);
    await vi.waitFor(() => expect(sends).toHaveLength(1));
    expect(sends[0]?.sessionId).toBe("approval");
    focused = true;
    svc.observe([row("focused", "checkpoint")]);
    await Promise.resolve();
    expect(sends).toHaveLength(1);
    expect(deps.isFocused()).toBe(true);
  });

  it.each(["granted", "denied", "unavailable"] as const)("records %s permission without claiming delivery", async permission => {
    const record = vi.fn();
    const { svc, sends } = setup({ ensurePermission: async () => permission, onPermissionResult: record });
    svc.observe([]); svc.observe([row("s1", "ask")]);
    await vi.waitFor(() => expect(record).toHaveBeenCalledWith(permission));
    expect(sends).toHaveLength(permission === "granted" ? 1 : 0);
  });

  it("withdraws settled or read sessions and aborts stale async clock work", async () => {
    const read = deferred<{ activeMs: number; identity: string } | undefined>();
    let signal!: AbortSignal;
    const started = vi.fn();
    const { svc, sends, cancel } = setup({ finishedRun: async (_, active) => { signal = active; started(); return read.promise; } });
    svc.observe([]); svc.observe([row("s1", "turn_finished")]);
    await vi.waitFor(() => expect(started).toHaveBeenCalled());
    svc.observe([]);
    expect(signal.aborted).toBe(true);
    read.resolve({ activeMs: 5000, identity: "old-turn" });
    await vi.waitFor(() => expect(cancel).toHaveBeenCalledWith(["s1"]));
    expect(sends).toHaveLength(0);
  });

  it("rechecks focus, preferences and presence after permission resolves", async () => {
    for (const changed of ["focus", "prefs", "read", "dispose", "connection"] as const) {
      const permission = deferred<EnsureNotificationPermissionResult>();
      let focused = false; let enabled = true; let connection = "engine-1";
      const started = vi.fn();
      const { svc, sends } = setup({ isFocused: () => focused, prefs: () => ({ enabled }), connection: () => connection, ensurePermission: async () => { started(); return permission.promise; } });
      svc.observe([]); svc.observe([row("s1", "ask")]);
      await vi.waitFor(() => expect(started).toHaveBeenCalled());
      if (changed === "focus") focused = true;
      if (changed === "prefs") enabled = false;
      if (changed === "read") svc.observe([]);
      if (changed === "dispose") svc.dispose();
      if (changed === "connection") connection = "engine-2";
      permission.resolve("granted");
      await Promise.resolve(); await Promise.resolve();
      expect(sends).toHaveLength(0);
    }
  });

  it("drops delivery cleanly when notification permission is refused without a subsequent clear", async () => {
    const permission = deferred<EnsureNotificationPermissionResult>();
    const started = vi.fn();
    const { svc, sends, cancel } = setup({
      isFocused: () => false,
      prefs: () => ({ enabled: true }),
      ensurePermission: async () => {
        started();
        return permission.promise;
      },
    });
    svc.observe([]);
    svc.observe([row("s1", "ask")]);
    await vi.waitFor(() => expect(started).toHaveBeenCalledOnce());
    permission.resolve("denied");
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
    expect(sends).toHaveLength(0);
    expect(cancel).not.toHaveBeenCalled();
    svc.dispose();
  });

  it("serializes withdrawal after an outstanding send and before its replacement", async () => {
    const delivered = deferred<void>();
    const order: string[] = [];
    const { svc } = setup({ send: async n => { order.push(n.body); if (order.length === 1) await delivered.promise; }, cancel: async () => { order.push("cancel"); } });
    svc.observe([]); svc.observe([row("s1", "ask")]);
    await vi.waitFor(() => expect(order).toHaveLength(1));
    svc.observe([row("s1", "checkpoint", "2026-10-18T00:01:00Z")]);
    expect(order).toHaveLength(1);
    delivered.resolve();
    await vi.waitFor(() => expect(order).toHaveLength(3));
    expect(order).toEqual(["Needs your input — Chat s1", "cancel", "Needs your approval — Chat s1"]);
  });

  it("resets on connection replacement and handles adapter failures without unhandled work", async () => {
    const { svc, sends } = setup({ ensurePermission: () => Promise.reject(new Error("unavailable")) });
    svc.observe([]); svc.observe([row("s1", "ask")]);
    svc.observe([], false);
    svc.observe([row("existing", "checkpoint")]);
    await Promise.resolve(); await Promise.resolve();
    expect(sends).toHaveLength(0);
  });
});
