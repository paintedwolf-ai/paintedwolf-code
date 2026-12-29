import { render, waitFor } from "@solidjs/testing-library";
import { createSignal, untrack } from "solid-js";
import { expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import type { ResidentPresence } from "../../ui/resident-surfaces.ts";
import { requestSourceRefresh, SOURCE_REFRESH_IDLE_MS } from "../source/source-refresh.ts";
import { requestScopeResolve, resolvedLensView, resolvedScope } from "../tree/scope-resolution.ts";
import { createFilesReviewScope } from "./files-review-scope.ts";
import { setSidebarScope } from "./review-pane.ts";

it("refreshes the addressed comparison and releases the resolver while the Files stage is idle", async () => {
  const project = "review-scope-residency";
  const [presence, setPresence] = createSignal<ResidentPresence>("active");
  const [chat, setChat] = createSignal({ id: "s1", title: "First chat", current_turn: 1 });
  const [sessionScoped, setSessionScoped] = createSignal(false);
  const read = vi.fn<LycaonClient["listProjectSourceWalk"]>(async (_project, options) => {
    const baseline = options?.baseline ?? "";
    return {
      baseline: baseline.startsWith("turn:") ? `${baseline},${untrack(chat).current_turn}` : baseline,
      files: [], git_changes: [], commands: [], turns: [], commit_available: false,
    };
  });
  const refreshWatchCoverage = vi.fn(async () => undefined);
  const client = stubClient({ listProjectSourceWalk: read });
  const appStore = { state: { get currentSession() { return chat(); } } } as unknown as AppStore;
  setSidebarScope(project, { kind: "commit" });

  function Probe() {
    createFilesReviewScope({
      projectId: () => project, client: () => client, appStore,
      chatSessionId: () => chat().id, sessionScoped, refreshWatchCoverage,
    });
    return null;
  }
  const view = render(() => (
    <ResidentPresenceProvider presence={presence()}>
      <span data-presence={presence()} />
      <Probe />
    </ResidentPresenceProvider>
  ));

  await waitFor(() => expect(resolvedScope(project).status).toBe("ready"));
  expect(read).toHaveBeenCalledExactlyOnceWith(project, expect.objectContaining({ baseline: "commit", sessionId: undefined }));

  // A shared checkout keeps the answer when the selected chat or its title changes.
  setChat({ id: "s2", title: "Second chat", current_turn: 7 });
  await waitFor(() => expect(resolvedLensView(project).subjectTitle).toBe("Second chat"));
  expect(read).toHaveBeenCalledTimes(1);
  setSessionScoped(true);
  await waitFor(() => expect(read).toHaveBeenCalledTimes(2));
  expect(read).toHaveBeenLastCalledWith(project, expect.objectContaining({ baseline: "commit", sessionId: "s2" }));

  setSidebarScope(project, { kind: "turn" });
  await waitFor(() => expect(resolvedScope(project).baseline).toBe("turn:s2,7"));
  setChat({ id: "s2", title: "Second chat", current_turn: 8 });
  await waitFor(() => expect(resolvedScope(project).baseline).toBe("turn:s2,8"));
  expect(read).toHaveBeenCalledTimes(4);

  setPresence("idle");
  // The following settled observer proves the idle transition was applied.
  await waitFor(() => expect(view.container.querySelector("[data-presence]")?.getAttribute("data-presence")).toBe("idle"));
  setChat({ id: "s3", title: "Third chat", current_turn: 3 });
  requestScopeResolve(project);
  expect(read).toHaveBeenCalledTimes(4);
  setPresence("pending");
  await waitFor(() => expect(resolvedScope(project).baseline).toBe("turn:s3,3"));
  expect(read).toHaveBeenCalledTimes(5);

  vi.useFakeTimers();
  try {
    requestSourceRefresh(project, { watchCoverage: true });
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(read).toHaveBeenCalledTimes(6);
    expect(refreshWatchCoverage).toHaveBeenCalledTimes(1);

    view.unmount();
    requestScopeResolve(project);
    requestSourceRefresh(project, { watchCoverage: true });
    await vi.advanceTimersByTimeAsync(SOURCE_REFRESH_IDLE_MS);
    expect(read).toHaveBeenCalledTimes(6);
    expect(refreshWatchCoverage).toHaveBeenCalledTimes(1);
  } finally {
    vi.useRealTimers();
  }
});

it("resolves chat A's turn when returning from chat B after switching from commit to turn scope on a shared checkout", async () => {
  const project = "review-scope-chat-a-b-a";
  const [chat, setChat] = createSignal({ id: "chat-a", title: "Chat A", current_turn: 5 });
  const read = vi.fn<LycaonClient["listProjectSourceWalk"]>(async (_project, options) => {
    const baseline = options?.baseline ?? "";
    return {
      baseline: baseline.startsWith("turn:") ? `${baseline},${untrack(chat).current_turn}` : baseline,
      files: [], git_changes: [], commands: [], turns: [], commit_available: true,
    };
  });
  const client = stubClient({ listProjectSourceWalk: read });
  const appStore = { state: { get currentSession() { return chat(); } } } as unknown as AppStore;
  setSidebarScope(project, { kind: "commit" });

  function Probe() {
    createFilesReviewScope({
      projectId: () => project,
      client: () => client,
      appStore,
      chatSessionId: () => chat().id,
      sessionScoped: () => false,
      refreshWatchCoverage: async () => undefined,
    });
    return null;
  }

  const view = render(() => (
    <ResidentPresenceProvider presence="active">
      <Probe />
    </ResidentPresenceProvider>
  ));

  try {
    // 1. Show commit scope in chat A (turn 5, shared checkout).
    await waitFor(() => expect(resolvedScope(project).status).toBe("ready"));
    expect(resolvedScope(project).baseline).toBe("commit");

    // 2. Switch to chat B (same turn 5, shared checkout).
    setChat({ id: "chat-b", title: "Chat B", current_turn: 5 });
    await waitFor(() => expect(resolvedLensView(project).subjectTitle).toBe("Chat B"));

    // 3. Choose turn scope while on chat B.
    setSidebarScope(project, { kind: "turn" });
    await waitFor(() => expect(resolvedScope(project).baseline).toBe("turn:chat-b,5"));

    // 4. Return to chat A: the pane must resolve chat A's turn, not keep chat B's turn.
    setChat({ id: "chat-a", title: "Chat A", current_turn: 5 });
    await waitFor(() => expect(resolvedScope(project).baseline).toBe("turn:chat-a,5"));
  } finally {
    view.unmount();
  }
});

it("re-reads when returning to a hidden pane even when chat, turn, and scope did not change", async () => {
  const project = "review-scope-hide-return";
  const [presence, setPresence] = createSignal<ResidentPresence>("active");
  const [chat] = createSignal({ id: "chat-a", title: "Chat A", current_turn: 3 });
  let commitAvailable = false;
  const read = vi.fn<LycaonClient["listProjectSourceWalk"]>(async (_project, options) => ({
    baseline: options?.baseline ?? "",
    files: [],
    git_changes: [],
    commands: [],
    turns: [],
    commit_available: commitAvailable,
  }));
  const client = stubClient({ listProjectSourceWalk: read });
  const appStore = { state: { get currentSession() { return chat(); } } } as unknown as AppStore;
  setSidebarScope(project, { kind: "new" });

  function Probe() {
    createFilesReviewScope({
      projectId: () => project,
      client: () => client,
      appStore,
      chatSessionId: () => chat().id,
      sessionScoped: () => false,
      refreshWatchCoverage: async () => undefined,
    });
    return null;
  }

  const view = render(() => (
    <ResidentPresenceProvider presence={presence()}>
      <span data-presence={presence()} />
      <Probe />
    </ResidentPresenceProvider>
  ));

  try {
    await waitFor(() => expect(resolvedScope(project).status).toBe("ready"));
    expect(read).toHaveBeenCalledTimes(1);
    expect(resolvedScope(project).commitAvailable).toBe(false);

    // Hide the pane so source refresh is unregistered, then let the host's answer change.
    setPresence("idle");
    await waitFor(() => expect(view.container.querySelector("[data-presence]")?.getAttribute("data-presence")).toBe("idle"));
    commitAvailable = true;

    // Show the pane again with the same chat, turn, and scope: it must re-read the new answer.
    setPresence("active");
    await waitFor(() => expect(read).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(resolvedScope(project).commitAvailable).toBe(true));
  } finally {
    view.unmount();
  }
});
