import { createEffect, createRoot, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import {
  getAppStateSnapshot,
  resetAppStateSnapshotForTests,
} from "./app-state-snapshot.ts";
import { createShellStore } from "./shell-store.ts";

describe("shell-store", () => {
  it("publishes whole navigation transitions and keeps the restore target until commit", () => {
    resetAppStateSnapshotForTests();
    const store = createShellStore("offline");
    const navigationChanged = vi.fn();
    const connectionChanged = vi.fn();
    const dispose = createRoot((dispose) => {
      createEffect(
        () => [
          store.state.activeProjectId,
          store.state.foreground?.sessionId,
          store.state.opening?.token,
        ],
        (navigation) => {
          navigationChanged(navigation);
        },
      );
      createEffect(
        () => store.state.connection,
        (connection) => {
          connectionChanged(connection);
        },
      );
      return dispose;
    });
    try {
      store.commitStageScope({ projectId: "previous", sessionId: "old" });
      flush();
      expect(navigationChanged).toHaveBeenLastCalledWith(["previous", "old", undefined]);
      expect(connectionChanged).toHaveBeenCalledExactlyOnceWith("offline");
      navigationChanged.mockClear();

      const token = store.beginWorkspaceOpening({ label: "next" });
      expect(store.state.opening).toEqual({ token, label: "next" });
      expect(store.state.activeProjectId).toBeNull();
      expect(store.state.foreground).toBeNull();
      expect(getAppStateSnapshot().lastActiveProjectId).toBe("previous");
      flush();
      expect(navigationChanged).toHaveBeenCalledExactlyOnceWith([null, undefined, token]);
      navigationChanged.mockClear();

      store.commitStageScope({ projectId: "next", sessionId: "chat" });
      store.abandonWorkspaceOpening(token);
      expect(store.state.activeProjectId).toBe("next");
      expect(getAppStateSnapshot().lastActiveProjectId).toBe("next");
      flush();
      expect(navigationChanged).toHaveBeenCalledExactlyOnceWith(["next", "chat", undefined]);
      expect(connectionChanged).toHaveBeenCalledTimes(1);
      navigationChanged.mockClear();

      store.setConnection("connected");
      expect(store.state.connection).toBe("connected");
      flush();
      expect(connectionChanged).toHaveBeenLastCalledWith("connected");
      expect(navigationChanged).not.toHaveBeenCalled();
    } finally {
      dispose();
      resetAppStateSnapshotForTests();
    }
  });

  it("commitStageScope binds active project and foreground", () => {
    const store = createShellStore("offline");
    store.commitStageScope({ projectId: "p1", sessionId: "s1" });
    expect(store.state.activeProjectId).toBe("p1");
    expect(store.state.foreground).toEqual({ projectId: "p1", sessionId: "s1" });
    expect(store.state.launch).toBeNull();
  });

  it("shows a Home launch as the foreground conversation before any project exists", () => {
    const store = createShellStore("offline");
    store.commitStageScope({ projectId: "p1", sessionId: "s1" });
    store.openLaunch("launch-1");
    expect(store.state).toMatchObject({
      activeProjectId: null,
      foreground: null,
      launch: { launchId: "launch-1" },
      opening: null,
    });
  });

  it("any other navigation replaces the launch foreground", () => {
    const store = createShellStore("connected");
    store.openLaunch("launch-1");
    store.beginStageSwitch({ projectId: "p2", kind: "cross-project" });
    expect(store.state.launch).toBeNull();

    store.openLaunch("launch-1");
    store.clearToHome();
    expect(store.state.launch).toBeNull();

    store.openLaunch("launch-1");
    store.commitStageScope({ projectId: "p1", sessionId: "s1" });
    expect(store.state.launch).toBeNull();
  });

  it("closing a launch leaves newer navigation alone", () => {
    const store = createShellStore("connected");
    store.openLaunch("launch-1");
    store.openLaunch("launch-2");
    store.closeLaunch("launch-1");
    expect(store.state.launch).toEqual({ launchId: "launch-2" });
    store.closeLaunch("launch-2");
    expect(store.state.launch).toBeNull();
  });

  it("keeps a bound launch only into the chat it was bound to", () => {
    const store = createShellStore("connected");
    const bound = { projectId: "p1", sessionId: "s1" };
    store.openLaunch("launch-1");
    store.bindLaunch("launch-2", bound);
    expect(store.state.launch).toEqual({ launchId: "launch-1" });

    store.bindLaunch("launch-1", bound);
    store.beginStageSwitch({ projectId: "p1", kind: "cross-project" });
    expect(store.state.launch).toEqual({ launchId: "launch-1", bound });
    store.beginStageSwitch({ projectId: "p1", kind: "same-project" });
    store.commitStageScope(bound);
    expect(store.state).toMatchObject({ activeProjectId: "p1", launch: { launchId: "launch-1", bound } });
    store.closeLaunch("launch-1");
    expect(store.state.launch).toBeNull();

    const leaves: Array<() => void> = [
      () => store.beginStageSwitch({ projectId: "p2", kind: "cross-project" }),
      () => store.commitStageScope({ projectId: "p1", sessionId: "s2" }),
      () => store.commitStageScope({ projectId: "p2", sessionId: "s1" }),
      () => store.beginWorkspaceOpening({ label: "Garden" }),
      () => store.openLaunch("launch-3"),
      () => store.clearToHome(),
    ];
    for (const leave of leaves) {
      store.openLaunch("launch-1");
      store.bindLaunch("launch-1", bound);
      leave();
      expect(store.state.launch?.launchId).not.toBe("launch-1");
    }
  });

  it("keeps an initial Home prompt with the foreground session", () => {
    const store = createShellStore("offline");
    store.commitStageScope({
      projectId: "p1",
      sessionId: "s1",
      initialPrompt: true,
    });
    expect(store.state.foreground).toEqual({
      projectId: "p1",
      sessionId: "s1",
      initialPrompt: true,
    });
  });

  it("beginStageSwitch same-project keeps foreground", () => {
    const store = createShellStore("offline");
    store.commitStageScope({ projectId: "p1", sessionId: "s1" });
    store.beginStageSwitch({ projectId: "p1", kind: "same-project" });
    expect(store.state.activeProjectId).toBe("p1");
    expect(store.state.foreground).toEqual({ projectId: "p1", sessionId: "s1" });
  });

  it("beginStageSwitch cross-project evicts stale foreground", () => {
    const store = createShellStore("offline");
    store.commitStageScope({ projectId: "p1", sessionId: "s1" });
    store.beginStageSwitch({ projectId: "p2", kind: "cross-project" });
    expect(store.state.activeProjectId).toBe("p2");
    expect(store.state.foreground).toBeNull();
  });

  it("clearToHome drops active project and foreground", () => {
    const store = createShellStore("offline");
    store.commitStageScope({ projectId: "p1", sessionId: "s1" });
    store.clearToHome();
    expect(store.state.activeProjectId).toBeNull();
    expect(store.state.foreground).toBeNull();
  });

  it("opens a workspace ahead of its project id without touching the restore target", () => {
    const store = createShellStore("connected");
    store.commitStageScope({ projectId: "p1", sessionId: "s1" });
    const token = store.beginWorkspaceOpening({ label: "widgets" });
    expect(store.state).toMatchObject({
      activeProjectId: null,
      foreground: null,
      opening: { token, label: "widgets" },
    });
  });

  it("hands the opening to the switch that names the project", () => {
    const store = createShellStore("connected");
    store.beginWorkspaceOpening({ label: "widgets" });
    store.beginStageSwitch({ projectId: "p2", kind: "cross-project" });
    expect(store.state.opening).toBeNull();
    expect(store.state.activeProjectId).toBe("p2");

    store.beginWorkspaceOpening({ label: "gadgets" });
    store.commitStageScope({ projectId: "p3", sessionId: "s3" });
    expect(store.state.opening).toBeNull();
    expect(store.state.activeProjectId).toBe("p3");
  });

  it("abandons only the open matching the token", () => {
    const store = createShellStore("connected");
    const first = store.beginWorkspaceOpening({ label: "first" });
    const second = store.beginWorkspaceOpening({ label: "second" });
    expect(second).toBeGreaterThan(first);

    store.abandonWorkspaceOpening(first);
    expect(store.state.opening).toEqual({ token: second, label: "second" });

    store.abandonWorkspaceOpening(second);
    expect(store.state).toMatchObject({
      activeProjectId: null,
      foreground: null,
      opening: null,
    });
  });

  it("Home recovery and a launch leave no opening behind", () => {
    const store = createShellStore("connected");
    store.beginWorkspaceOpening({ label: "widgets" });
    store.clearToHome();
    expect(store.state.opening).toBeNull();

    store.beginWorkspaceOpening({ label: "widgets" });
    store.openLaunch("launch-1");
    expect(store.state.opening).toBeNull();
  });

  it("evicting active project clears active foreground", () => {
    const store = createShellStore("offline");
    store.commitStageScope({ projectId: "p1", sessionId: "s1" });
    store.evictProjectConversations("p1");
    expect(store.state.activeProjectId).toBeNull();
    expect(store.state.foreground).toBeNull();
  });
});
