import { publishNotice } from "../notices/notice-store.ts";
import { isTauriRuntime } from "../platform/runtime.ts";

/** How long a copied secret stays available for paste before Den clears it. */
export const SECRET_COPY_LIFETIME_MS = 60_000;
const SECRET_CLEAR_RETRY_LIMIT = 3;
const SECRET_CLEAR_RETRY_DELAY_MS = 1_000;

/** Identifies one native clipboard generation without reading its contents. */
export type SecretClipboardCopy = number;

export type SecretClipboardAdapter = {
  write: (text: string) => Promise<SecretClipboardCopy>;
  clear: (copy: SecretClipboardCopy) => Promise<void>;
  onClearFailed?: (error: unknown) => void;
};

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

function defaultNotifyClearFailed(): void {
  publishNotice({
    title: "Could not clear copied secret",
    message: "The copied secret may still be on your clipboard. Clear it manually.",
    severity: "warning",
  });
}

/**
 * Per-copy expiry timers for copied secrets. Each acknowledged write schedules
 * one relative timer so wall-clock jumps never extend a lease; remasking never
 * clears, and native ownership decides whether a copy is still current.
 */
export function secretClipboardLease(adapter: SecretClipboardAdapter = {
  write: writeSecretClipboardText,
  clear: clearSecretClipboardText,
}) {
  let latestRequest = 0;
  let latestAck = 0;
  const notifyClearFailed = adapter.onClearFailed ?? defaultNotifyClearFailed;

  const clearWithRetries = (copy: SecretClipboardCopy, ack: number, attempt: number): void => {
    void adapter.clear(copy).catch((error) => {
      if (ack !== latestAck) return;
      if (attempt < SECRET_CLEAR_RETRY_LIMIT) {
        setTimeout(() => {
          if (ack !== latestAck) return;
          clearWithRetries(copy, ack, attempt + 1);
        }, SECRET_CLEAR_RETRY_DELAY_MS * 2 ** attempt);
        return;
      }
      notifyClearFailed(error);
    });
  };

  const write = async (text: string): Promise<boolean> => {
    const request = ++latestRequest;
    const copy = await adapter.write(text);
    const ack = ++latestAck;
    setTimeout(() => {
      clearWithRetries(copy, ack, 0);
    }, SECRET_COPY_LIFETIME_MS);
    return request === latestRequest;
  };

  return { write };
}
