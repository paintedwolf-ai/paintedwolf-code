import { isTauriRuntime } from "../platform/runtime.ts";

/** How long a copied secret stays available for paste before Den clears it. */
export const SECRET_COPY_LIFETIME_MS = 60_000;

/** Identifies one native clipboard generation without reading its contents. */
export type SecretClipboardCopy = number;

export async function writeSecretClipboardText(text: string): Promise<SecretClipboardCopy> {
  if (!isTauriRuntime()) throw new Error("Secret clipboard is unavailable");
  const { invoke } = await import("@tauri-apps/api/core");
  return invoke<number>("write_secret_text", { text });
}

export async function clearSecretClipboardText(copy: SecretClipboardCopy): Promise<void> {
  if (!isTauriRuntime()) return;
  const { invoke } = await import("@tauri-apps/api/core");
  await invoke("clear_secret_text", { copy });
}

/**
 * Per-copy expiry timers for copied secrets. Each acknowledged write schedules
 * one relative timer so wall-clock jumps never extend a lease; remasking never
 * clears, and native ownership decides whether a copy is still current.
 */
export function secretClipboardLease(adapter = {
  write: writeSecretClipboardText,
  clear: clearSecretClipboardText,
}) {
  let latestRequest = 0;
  const timers = new Set<ReturnType<typeof setTimeout>>();

  const write = async (text: string): Promise<boolean> => {
    const request = ++latestRequest;
    const copy = await adapter.write(text);
    const timer = setTimeout(() => {
      timers.delete(timer);
      void adapter.clear(copy).catch(() => {});
    }, SECRET_COPY_LIFETIME_MS);
    timers.add(timer);
    return request === latestRequest;
  };

  const dispose = () => {
    for (const timer of timers) clearTimeout(timer);
    timers.clear();
  };

  return { write, dispose };
}
