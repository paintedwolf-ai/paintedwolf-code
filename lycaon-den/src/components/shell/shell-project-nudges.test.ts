// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { expect, it, onTestFinished, vi } from "vitest";
import { createAppStore } from "../../store/app-state.ts";
import { createShellProjectNudges } from "./shell-project-nudges.ts";

const capture = vi.hoisted(() => vi.fn());
vi.mock("../../home/capture-thumbnail.ts", () => ({ captureProjectThumbnail: capture }));
vi.mock("../../home/thumbnail-store.ts", () => ({ shouldCaptureProjectThumbnail: () => true }));

it("cancels a pending thumbnail when navigation changes and captures only the current project", () => {
  vi.useFakeTimers();
  onTestFinished(() => { vi.useRealTimers(); });
  const appStore = createAppStore();
  const [projectId, setProjectId] = createSignal("first");
  const [nav, setNav] = createSignal<"projects" | "chats">("projects");
  const activeChat = () => ({ projectId: projectId(), sessionId: "session" });
  appStore.actions.setCurrentSession({
    id: "session", project_id: "first", status: "idle", title: "Current chat",
  } as Parameters<typeof appStore.actions.setCurrentSession>[0]);
  appStore.actions.installTranscriptBaseline("session", [{
    id: "message", role: "user", content: "Review this project",
    origin: "user", authority: "user", trust_tier: "trusted",
    created_at: "2026-10-01T00:00:00Z", seq: 1, ord: 1,
  }], 1);
  flush();

  const dispose = createRoot((dispose) => {
    createShellProjectNudges({
      appStore, activeProjectId: projectId, activeProject: () => undefined,
      activeChat, readyChat: activeChat, nav,
      stageScope: () => ({ phase: "project-empty", project_id: projectId(), session_id: null }),
      identityReady: () => false, windowNavCollapsed: () => true,
    }).observePresentation();
    return dispose;
  });
  onTestFinished(dispose);
  flush();
  vi.advanceTimersByTime(1000);

  flush(() => setNav("chats"));
  vi.advanceTimersByTime(1000);
  expect(capture).not.toHaveBeenCalled();

  flush(() => {
    setProjectId("current");
    setNav("projects");
  });
  vi.advanceTimersByTime(1500);
  expect(capture).toHaveBeenCalledExactlyOnceWith("current", expect.objectContaining({
    sessionTitle: "Current chat", stage: "projects", messageCount: 1,
  }));
});
