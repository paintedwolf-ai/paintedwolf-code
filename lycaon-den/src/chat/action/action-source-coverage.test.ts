import { createRoot } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import type { ActionFact } from "../../api/types.ts";
import { applySourceChangesEvent } from "../../files/source/source-events.ts";
import { invalidateSourceHistory, invalidateSourceQueries, subscribeSourceInvalidation } from "../../files/source/source-invalidation.ts";
import { stubClient } from "../../test/client-fixture.ts";
import type { CardAction } from "./action-merge.ts";
import { activityCoverageNotices, useActionCoverage } from "./action-source-coverage.ts";

describe("command activity coverage", () => {
  it("says nothing when every folder was compared", () => {
    expect(activityCoverageNotices([{ folder: "/work/app", coverage: "complete" }])).toEqual([]);
    expect(activityCoverageNotices()).toEqual([]);
  });

  it("names a folder that was not observed and why", () => {
    expect(activityCoverageNotices([
      { folder: "/srv/shared", coverage: "not_observed", reason: "time_budget" },
      { folder: "/", coverage: "not_observed", reason: "unconfined" },
    ])).toEqual([
      "/srv/shared was not observed: the observation ran out of time.",
      "Everything outside the project was not observed: the command ran without confinement, so it could have changed files anywhere.",
    ]);
  });

  it("lists what a partial folder skipped once", () => {
    const partial: NonNullable<ActionFact["source_coverage"]>[number] = {
      folder: "/home/me", coverage: "partial",
      boundaries: [{ path: "node_modules", reason: "scope" }, { path: "photos", reason: "walk_budget" }], omitted_boundaries: 3,
    };
    expect(activityCoverageNotices([partial, partial])).toEqual([
      "Not every folder in /home/me was compared. Skipped node_modules (outside the source scope), photos (the entry limit was reached), 3 more.",
    ]);
  });
});

function actionWithWindows(windows: string[]): CardAction {
  return {
    label: "Run command",
    status: "done",
    ran: { text: "ls", noun: "command" },
    facts: [{ kind: "source_observation", source_windows: windows }],
    row: [],
    links: [{ kind: "input" }],
  };
}

const flush = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

describe("useActionCoverage", () => {
  it("stops re-polling a pruned command window on command_observation_not_found", async () => {
    const getObservation = vi.fn().mockRejectedValue(
      new LycaonApiError("pruned", 404, "command_observation_not_found"),
    );
    const client = stubClient({ getProjectSourceCommandObservation: getObservation });
    const dispose = createRoot((d) => {
      useActionCoverage(() => actionWithWindows(["win-pruned"]), {
        client,
        projectId: "proj-1",
        sessionId: "sess-1",
      });
      return d;
    });
    try {
      await vi.waitFor(() => expect(getObservation).toHaveBeenCalledTimes(1));
      await flush();

      invalidateSourceHistory({ projectId: "proj-1" });
      await flush();
      invalidateSourceHistory({ projectId: "proj-1" });
      await flush();

      expect(getObservation).toHaveBeenCalledTimes(1);
    } finally {
      dispose();
    }
  });

  it("shares terminal results across concurrent cards and remounts within one chat and client", async () => {
    const lookup = vi.fn().mockRejectedValue(new LycaonApiError("missing", 404, "command_observation_not_found"));
    const client = stubClient({ getProjectSourceCommandObservation: lookup });
    const mount = (sessionId: string, projectId = "proj", connection = client) => createRoot((dispose) => {
      useActionCoverage(() => actionWithWindows(["missing"]), { client: connection, projectId, sessionId });
      return dispose;
    });
    const first = mount("chat");
    const second = mount("chat");
    await flush();
    first();
    second();
    const reopened = mount("chat");
    invalidateSourceHistory({ projectId: "proj" });
    await flush();
    expect(lookup).toHaveBeenCalledTimes(1);
    reopened();
    const otherChat = mount("other");
    const otherProject = mount("chat", "other");
    const otherClient = mount("chat", "proj", stubClient({ getProjectSourceCommandObservation: lookup }));
    await flush();
    expect(lookup).toHaveBeenCalledTimes(4);
    otherChat();
    otherProject();
    otherClient();
  });

  it("retries transient errors on source invalidation until settled", async () => {
    const getObservation = vi.fn()
      .mockRejectedValueOnce(new LycaonApiError("temporary", 500, "internal_error"))
      .mockResolvedValueOnce({
        settling: false,
        coverage: [{ folder: "/work/app", coverage: "complete" }],
      });
    const client = stubClient({ getProjectSourceCommandObservation: getObservation });
    const dispose = createRoot((d) => {
      useActionCoverage(() => actionWithWindows(["win-retry"]), {
        client,
        projectId: "proj-1",
        sessionId: "sess-1",
      });
      return d;
    });
    try {
      await vi.waitFor(() => expect(getObservation).toHaveBeenCalledTimes(1));
      await flush();

      invalidateSourceHistory({ projectId: "proj-1" });
      await vi.waitFor(() => expect(getObservation).toHaveBeenCalledTimes(2));
      await flush();

      invalidateSourceHistory({ projectId: "proj-1" });
      await flush();
      expect(getObservation).toHaveBeenCalledTimes(2);
    } finally {
      dispose();
    }
  });

  it("delivers coverage for a live settling window while stopping retries on a pruned window", async () => {
    let livePolls = 0;
    let prunedPolls = 0;
    const getObservation = vi.fn(async (_projectId: string, _sessionId: string, windowId: string) => {
      if (windowId === "win-pruned") {
        prunedPolls += 1;
        throw new LycaonApiError("pruned", 404, "command_observation_not_found");
      }
      livePolls += 1;
      if (livePolls === 1) {
        return { settling: true, coverage: [] };
      }
      return {
        settling: false,
        coverage: [{ folder: "/srv/shared", coverage: "not_observed" as const, reason: "time_budget" as const }],
      };
    });
    const client = stubClient({ getProjectSourceCommandObservation: getObservation });
    let resolved!: () => CardAction;
    const dispose = createRoot((d) => {
      resolved = useActionCoverage(() => actionWithWindows(["win-live", "win-pruned"]), {
        client,
        projectId: "proj-1",
        sessionId: "sess-1",
      });
      return d;
    });
    try {
      await vi.waitFor(() => expect(livePolls).toBe(1));
      await vi.waitFor(() => expect(prunedPolls).toBe(1));
      await flush();
      expect(resolved().facts.find((f) => f.kind === "source_observation")?.caption).toContain("unavailable");

      invalidateSourceHistory({ projectId: "proj-1" });
      await vi.waitFor(() => expect(livePolls).toBe(2));
      await flush();
      expect(prunedPolls).toBe(1);
      expect(resolved().facts.find((f) => f.kind === "source_observation")?.source_coverage).toEqual([
        { folder: "/srv/shared", coverage: "not_observed", reason: "time_budget" },
      ]);

      invalidateSourceHistory({ projectId: "proj-1" });
      await flush();
      expect(livePolls).toBe(2);
      expect(prunedPolls).toBe(1);
    } finally {
      dispose();
    }
  });

  it("resolves a pending command window after a history-only source_changed event without notifying content subscribers", async () => {
    const getObservation = vi.fn()
      .mockResolvedValueOnce({ settling: true, coverage: [] })
      .mockResolvedValueOnce({
        settling: false,
        coverage: [{ folder: "/work/app", coverage: "not_observed" as const, reason: "time_budget" as const }],
      });
    const client = stubClient({ getProjectSourceCommandObservation: getObservation });
    const contentSubscriber = vi.fn();
    const unsubContent = subscribeSourceInvalidation(contentSubscriber);
    let resolved!: () => CardAction;
    const dispose = createRoot((d) => {
      resolved = useActionCoverage(() => actionWithWindows(["win-history-only"]), {
        client,
        projectId: "proj-history",
        sessionId: "sess-1",
      });
      return d;
    });
    try {
      await vi.waitFor(() => expect(getObservation).toHaveBeenCalledTimes(1));
      await flush();

      // Content-only invalidation does not re-poll a history subscriber.
      invalidateSourceQueries({ projectId: "proj-history" });
      await flush();
      expect(getObservation).toHaveBeenCalledTimes(1);
      expect(contentSubscriber).toHaveBeenCalledTimes(1);

      // A history-only source_changed event resolves the settling window without notifying content subscribers.
      applySourceChangesEvent({
        project_id: "proj-history",
        workspace_id: "ws-main",
        workspace_kind: "project",
        resync: false,
        changes: [],
      });
      await vi.waitFor(() => expect(getObservation).toHaveBeenCalledTimes(2));
      await flush();

      expect(contentSubscriber).toHaveBeenCalledTimes(1);
      expect(resolved().facts.find((f) => f.kind === "source_observation")?.source_coverage).toEqual([
        { folder: "/work/app", coverage: "not_observed", reason: "time_budget" },
      ]);
    } finally {
      dispose();
      unsubContent();
    }
  });
});
