import { createEffect, createSignal, untrack, type Accessor } from "solid-js";
import type { SessionMode } from "../api/types.ts";
import { chatPrefsReady, defaultSessionModePref } from "../settings/chat/chat-prefs.ts";

export function createHomeIdeaDraftMode(visible: Accessor<boolean>, hasDraft: Accessor<boolean>) {
  const [mode, setMode] = createSignal<SessionMode | undefined>(untrack(() =>
    chatPrefsReady() ? defaultSessionModePref() : undefined,
  ));
  let picked = false;

  createEffect(() => [visible(), chatPrefsReady(), defaultSessionModePref()] as const, ([shown, ready, configured]) => {
    if (shown && ready && untrack(() => mode() === undefined || (!picked && !hasDraft()))) {
      setMode(configured);
    }
  });

  return {
    mode,
    select(value: SessionMode) {
      picked = true;
      setMode(value);
    },
    clear() {
      picked = false;
      if (chatPrefsReady()) setMode(defaultSessionModePref());
    },
  };
}
