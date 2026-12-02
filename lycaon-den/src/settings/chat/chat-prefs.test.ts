// @vitest-environment jsdom
import { beforeEach, describe, expect, it } from "vitest";
import { EMPTY_APP_STATE_V1 } from "../../../shared/app-state-types.ts";
import { parseAppState } from "../../platform/persistence/app-state-parse.ts";
import { loadAppState } from "../../platform/persistence/app-state.ts";
import { flushAppState, getAppStateSnapshot, setAppStateSnapshot } from "../../store/app-state-snapshot.ts";
import {
  defaultSessionModePref,
  messageTimesPref,
  saveDefaultSessionMode,
  resolveMessageTimes,
  saveMessageTimes,
  syncChatPrefsFromSnapshot,
} from "./chat-prefs.ts";

describe("chat-prefs", () => {
  beforeEach(() => {
    localStorage.clear();
    setAppStateSnapshot({ ...EMPTY_APP_STATE_V1 });
    syncChatPrefsFromSnapshot();
  });

  it("shows message times on hover by default", () => {
    expect(resolveMessageTimes()).toBe("hover");
    expect(messageTimesPref()).toBe("hover");
  });

  it("persists the message times choice through save and load", async () => {
    const saving = saveMessageTimes("always");
    await flushAppState();
    await saving;
    expect(messageTimesPref()).toBe("always");
    expect(getAppStateSnapshot().chat?.messageTimes).toBe("always");
    const loaded = await loadAppState();
    expect(loaded.chat?.messageTimes).toBe("always");
  });

  it("persists the configured default mode alongside existing chat preferences", async () => {
    const saving = saveMessageTimes("always");
    await flushAppState();
    await saving;
    const savingMode = saveDefaultSessionMode("ask");
    expect(defaultSessionModePref()).toBe("ask");
    expect(getAppStateSnapshot().chat).toEqual({ messageTimes: "always", defaultSessionMode: "ask" });
    await flushAppState();
    await savingMode;
    expect((await loadAppState()).chat).toEqual({ messageTimes: "always", defaultSessionMode: "ask" });
  });

  it.each([{ lastStartedMode: "ask" }, { defaultSessionMode: "planning" }])("defaults to Agent for %j", (chat) => {
    setAppStateSnapshot(parseAppState({ ...EMPTY_APP_STATE_V1, chat }));
    syncChatPrefsFromSnapshot();
    expect(defaultSessionModePref()).toBe("agent");
  });

  it("reads a stored choice back into the preference", () => {
    setAppStateSnapshot({ ...EMPTY_APP_STATE_V1, chat: { messageTimes: "always" } });
    syncChatPrefsFromSnapshot();
    expect(messageTimesPref()).toBe("always");
  });
});
