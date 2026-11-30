import { createEffect, createSignal, on, type Accessor } from "solid-js";
import type { SessionMode } from "../api/types.ts";
import { chatPrefsReady, defaultSessionModePref } from "../settings/chat/chat-prefs.ts";

export function createHomeIdeaDraftMode(visible: Accessor<boolean>, hasDraft: Accessor<boolean>) {
  const [mode, setMode] = createSignal<SessionMode | undefined>(chatPrefsReady() ? defaultSessionModePref() : undefined);
  let picked = false;

  createEffect(on([visible, chatPrefsReady, defaultSessionModePref], ([shown, ready]) => {
    if (shown && ready && (mode() === undefined || (!picked && !hasDraft()))) {
      setMode(defaultSessionModePref());
    }
  }));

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
