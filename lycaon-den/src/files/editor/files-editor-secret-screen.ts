import { createStore } from "solid-js";
import type { SecretScreen } from "../../api/types.ts";

type ScreenState = Record<string, SecretScreen | undefined>;

const current = new Map<string, SecretScreen>();
const [screens, setScreens] = createStore<ScreenState>({}, { shallow: true });

export function setFilesEditorSecretScreen(
  bufferKey: string,
  screen: SecretScreen | null | undefined,
): void {
  if (screen) current.set(bufferKey, screen);
  else current.delete(bufferKey);
  setScreens((state) => {
    if (screen) state[bufferKey] = screen;
    else delete state[bufferKey];
  });
}

export function clearFilesEditorSecretScreen(bufferKey: string): void {
  setFilesEditorSecretScreen(bufferKey, null);
}

export function filesEditorSecretScreen(bufferKey: string): SecretScreen | undefined {
  // Menu commands can read newly accepted metadata before effects flush.
  void screens[bufferKey];
  return current.get(bufferKey);
}
