import { beforeEach, describe, expect, it, vi } from "vitest";
import { createShellChatActions } from "./shell-chat-actions.ts";
import { createAppStore } from "../../store/app-state.ts";
import type { ActiveChat } from "../../shell/stage-scope.ts";

const lifecycle = vi.hoisted(() => ({
  sendChatPrompt: vi.fn(async (..._args: unknown[]) => undefined),
  stopChatActivity: vi.fn(async (..._args: unknown[]) => undefined),
}));
vi.mock("../../chat/session/session-lifecycle.ts", () => lifecycle);

const page: ActiveChat = { projectId: "project-a", sessionId: "session-a" };
const other: ActiveChat = { projectId: "project-b", sessionId: "session-b" };

function actionsWith(ready: ActiveChat | null) {
  const reportError = vi.fn();
  const actions = createShellChatActions({
    appStore: createAppStore(), recents: {} as never, readyChat: () => ready, reportError,
  });
  return { actions, reportError };
}

beforeEach(() => vi.clearAllMocks());

describe("the actions of a chat page", () => {
  it("sends to the chat of the page", async () => {
    const { actions, reportError } = actionsWith(page);
    await actions.sendPrompt(page, { text: "Hello" });
    expect(lifecycle.sendChatPrompt.mock.calls[0]?.slice(3, 6)).toEqual(["session-a", "project-a", "Hello"]);
    expect(reportError).not.toHaveBeenCalled();
  });

  it.each([["another chat", other], ["no chat", null]] as const)("keeps the text while %s is in front", async (_, ready) => {
    const { actions, reportError } = actionsWith(ready);
    expect(await actions.sendPrompt(page, { text: "Hello" })).toBe(false);
    expect(lifecycle.sendChatPrompt).not.toHaveBeenCalled();
    expect(reportError).toHaveBeenCalledOnce();
  });

  it.each([page, other])("stops the chat it is given, not the one in front", async (ready) => {
    await actionsWith(ready).actions.stopChat(page);
    expect(lifecycle.stopChatActivity.mock.calls[0]?.slice(2)).toEqual(["session-a", "project-a"]);
  });
});
