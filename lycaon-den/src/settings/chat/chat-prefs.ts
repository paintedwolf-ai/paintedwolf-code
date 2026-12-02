import { createSignal } from "solid-js";
import type { SessionMode } from "../../api/types.ts";
import type { DenChatPrefs, DenMessageTimes } from "../../../shared/app-state-types.ts";
import {
  getAppStateSnapshot,
} from "../../store/app-state-snapshot.ts";
import { persistAppStateInBackground } from "../../store/app-state-background-write.ts";

const DEFAULT_MESSAGE_TIMES: DenMessageTimes = "hover";

const [reactiveMessageTimes, publishMessageTimes] = createSignal<DenMessageTimes>(DEFAULT_MESSAGE_TIMES);
const [reactiveDefaultSessionMode, publishDefaultSessionMode] = createSignal<SessionMode>("agent");
const [reactivePrefsReady, publishPrefsReady] = createSignal(false);
let messageTimes: DenMessageTimes = DEFAULT_MESSAGE_TIMES;
let defaultSessionMode: SessionMode = "agent";
let prefsReady = false;

export function chatPrefsReady(): boolean {
  void reactivePrefsReady();
  return prefsReady;
}

export function defaultSessionModePref(): SessionMode {
  void reactiveDefaultSessionMode();
  return defaultSessionMode;
}

export async function saveDefaultSessionMode(mode: SessionMode): Promise<void> {
  if (defaultSessionMode === mode) return;
  defaultSessionMode = mode;
  publishDefaultSessionMode(mode);
  await persistAppStateInBackground({
    chat: { ...getAppStateSnapshot().chat, defaultSessionMode: mode },
  });
}

/** When the person's own messages show their time. */
export function messageTimesPref(): DenMessageTimes {
  void reactiveMessageTimes();
  return messageTimes;
}

export function resolveMessageTimes(prefs?: DenChatPrefs): DenMessageTimes {
  return prefs?.messageTimes ?? DEFAULT_MESSAGE_TIMES;
}

export function syncChatPrefsFromSnapshot(): void {
  const prefs = getAppStateSnapshot().chat;
  // Session admission may use the newly synchronized preferences this turn.
  messageTimes = resolveMessageTimes(prefs);
  defaultSessionMode = prefs?.defaultSessionMode === "ask" ? "ask" : "agent";
  prefsReady = true;
  publishMessageTimes(messageTimes);
  publishDefaultSessionMode(defaultSessionMode);
  publishPrefsReady(prefsReady);
}

export async function saveMessageTimes(value: DenMessageTimes): Promise<void> {
  messageTimes = value;
  publishMessageTimes(value);
  await persistAppStateInBackground({
    chat: {
      ...getAppStateSnapshot().chat,
      messageTimes: value,
    },
  });
}
