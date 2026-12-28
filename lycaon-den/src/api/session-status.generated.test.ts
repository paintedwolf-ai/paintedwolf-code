import { describe, expect, it } from "vitest";
import { isEnterableSessionStatus } from "./session-status.generated.ts";
import { SESSION_STATUS } from "./vocab.generated.ts";
import { mergeCreatedSessionBootstrap } from "../chat/session/session-lifecycle.ts";
import type { Session, SessionStatus } from "./types.ts";

function sessionWithStatus(status: SessionStatus): Session {
  return {
    id: "sess-1",
    project_id: "proj-1",
    title: "Session",
    status,
    mode: "agent",
    posture: "build",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    started: status !== "preparing",
  } as Session;
}

describe("compiled SessionStatus projection", () => {
  it("classifies initial-only vs transition-reachable states across the full vocabulary", () => {
    const allStatuses = Object.values(SESSION_STATUS);
    const enterable = allStatuses.filter((status) => isEnterableSessionStatus(status));
    const nonEnterable = allStatuses.filter((status) => !isEnterableSessionStatus(status));

    expect(nonEnterable).toEqual(["preparing"]);
    expect(enterable).toEqual(["idle", "busy", "error"]);
  });

  it("rejects stale initial-only snapshot regression while admitting reachable status transitions", () => {
    for (const liveStatus of ["idle", "busy", "error"] as const) {
      const merged = mergeCreatedSessionBootstrap(
        sessionWithStatus(liveStatus),
        sessionWithStatus("preparing"),
      );
      expect(merged.status).toBe(liveStatus);
    }

    const transitions: ReadonlyArray<[SessionStatus, SessionStatus]> = [
      ["preparing", "idle"],
      ["preparing", "error"],
      ["idle", "busy"],
      ["busy", "idle"],
      ["busy", "error"],
      ["error", "idle"],
      ["error", "busy"],
    ];
    for (const [liveStatus, nextStatus] of transitions) {
      const merged = mergeCreatedSessionBootstrap(
        sessionWithStatus(liveStatus),
        sessionWithStatus(nextStatus),
      );
      expect(merged.status).toBe(nextStatus);
    }
  });
});
