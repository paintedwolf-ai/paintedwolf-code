import { describe, expect, it, vi } from "vitest";
import type { ProgressDigest, Session } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { noteProgressRevision, progressOwed, refreshProgress } from "./progress-actions.ts";

function session(id: string, rootSessionId = id): Session {
  return {
    mode: "agent",
    started: true,
    root_session_id: rootSessionId,
    id,
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    project_id: "proj-1",
    workspace_path: "/tmp/p",
    posture: "build",
    status: "idle",
    created_at: "2026-01-01T00:00:00Z",
    activity_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
  };
}

function digest(revision: number): ProgressDigest {
  return { revision, steps: [] };
}

describe("progress actions owed revision tracking", () => {
  it("tracks owed revisions above applied progress and clears when covered", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(session("s1"));
    appStore.actions.setProgress("s1", appStore.state.sessionViewEpoch, digest(2));

    expect(progressOwed(appStore)).toBe(false);
    noteProgressRevision(appStore, 2);
    expect(progressOwed(appStore)).toBe(false);

    noteProgressRevision(appStore, 4);
    expect(progressOwed(appStore)).toBe(true);
    // Lower revision does not lower owed revision.
    noteProgressRevision(appStore, 3);
    expect(progressOwed(appStore)).toBe(true);

    // Stale response leaves revision owed.
    const staleClient = stubClient({ getSessionProgress: vi.fn(async () => digest(3)) });
    await refreshProgress(appStore, staleClient, "s1");
    expect(appStore.state.progress?.revision).toBe(3);
    expect(progressOwed(appStore)).toBe(true);

    // Covering response clears owed revision.
    const coveringClient = stubClient({ getSessionProgress: vi.fn(async () => digest(5)) });
    await refreshProgress(appStore, coveringClient, "s1");
    expect(appStore.state.progress?.revision).toBe(5);
    expect(progressOwed(appStore)).toBe(false);
  });

  it("clears owed revision when progress is installed directly or view epoch changes", () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(session("s1"));
    noteProgressRevision(appStore, 3);
    expect(progressOwed(appStore)).toBe(true);

    appStore.actions.setProgress("s1", appStore.state.sessionViewEpoch, digest(3));
    expect(progressOwed(appStore)).toBe(false);

    noteProgressRevision(appStore, 5);
    expect(progressOwed(appStore)).toBe(true);
    appStore.actions.setCurrentSession(session("s2"));
    expect(progressOwed(appStore)).toBe(false);
  });

  it("ignores empty session ids and minRevision regressions", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(session("s1"));
    const getSessionProgress = vi.fn(async () => digest(2));
    const client = stubClient({ getSessionProgress });

    expect(await refreshProgress(appStore, client, "   ")).toBeUndefined();
    expect(getSessionProgress).not.toHaveBeenCalled();

    noteProgressRevision(appStore, 4);
    expect(await refreshProgress(appStore, client, "s1", 4)).toBeUndefined();
    expect(progressOwed(appStore)).toBe(true);
  });
});
