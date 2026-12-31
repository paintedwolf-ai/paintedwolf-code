import { createSignal, onCleanup, untrack } from "solid-js";
import { TAURI_PLATFORM } from "../../shared/shell-vocabulary.generated.ts";
import { publishNotice } from "../notices/notice-store.ts";
import { isTauriRuntime, tauriPlatform } from "../platform/runtime.ts";

/** Distinguishes an empty clipboard from an unreadable one. */
export type ClipboardRead =
  | { readable: true; text: string }
  | { readable: false };

export type CopyToClipboardOptions = {
  /** Called only after the clipboard write succeeds. */
  onCopied?: () => void;
  /** Called instead of publishing a notice when the write fails. */
  onFailed?: (error: unknown) => void;
  /** Short noun for the failure notice, e.g. "path" -> "Could not copy path to the clipboard." */
  label?: string;
};

/**
 * Writes text through writeClipboardText and reports the outcome:
 * runs onCopied only after success, otherwise runs onFailed or publishes one short notice.
 */
export async function copyToClipboard(
  text: string,
  options?: CopyToClipboardOptions,
): Promise<boolean> {
  try {
    await writeClipboardText(text);
    options?.onCopied?.();
    return true;
  } catch (error) {
    if (options?.onFailed) {
      options.onFailed(error);
    } else {
      const target = options?.label ? ` ${options.label}` : "";
      publishNotice({
        code: "clipboard_write_failed",
        title: "Copy failed",
        message: `Could not copy${target} to the clipboard.`,
        severity: "warning",
      });
    }
    return false;
  }
}

/**
 * Reactive copy feedback bound to the newest press:
 * clears any previous tick when a new copy starts, shows copied only after the
 * newest write succeeds, and reports failures through copyToClipboard.
 */
export function createCopyFeedback(
  durationMs = 1400,
  writer: (text: string, options?: CopyToClipboardOptions) => Promise<boolean> = copyToClipboard,
) {
  const [copied, setCopied] = createSignal(false);
  let attempt = 0;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let disposed = false;

  const clear = () => {
    clearTimeout(timer);
    timer = undefined;
    if (untrack(copied)) setCopied(false);
  };

  onCleanup(() => {
    disposed = true;
    attempt += 1;
    clearTimeout(timer);
    timer = undefined;
  });

  const copy = async (
    textOrRead: string | (() => Promise<string>),
    options?: Omit<CopyToClipboardOptions, "onCopied">,
  ): Promise<boolean> => {
    const seq = ++attempt;
    clear();
    let text: string;
    try {
      text = typeof textOrRead === "function" ? await textOrRead() : textOrRead;
    } catch (error) {
      if (disposed || seq !== attempt) return false;
      if (options?.onFailed) {
        options.onFailed(error);
      } else {
        const target = options?.label ? ` ${options.label}` : "";
        publishNotice({
          code: "clipboard_write_failed",
          title: "Copy failed",
          message: `Could not copy${target} to the clipboard.`,
          severity: "warning",
        });
      }
      return false;
    }
    if (disposed || seq !== attempt) return false;
    return writer(text, {
      ...options,
      onCopied: () => {
        if (disposed || seq !== attempt) return;
        setCopied(true);
        clearTimeout(timer);
        timer = setTimeout(() => {
          timer = undefined;
          if (!disposed && seq === attempt) setCopied(false);
        }, durationMs);
      },
      onFailed: options?.onFailed
        ? (error) => {
            if (disposed || seq !== attempt) return;
            clear();
            options.onFailed?.(error);
          }
        : undefined,
    });
  };

  return {
    copied,
    copy,
    reset: () => {
      attempt += 1;
      clear();
    },
  };
}

/** Clipboard write that throws when the platform has no clipboard. */
export async function writeClipboardText(text: string): Promise<void> {
  if (isTauriRuntime()) {
    const { invoke } = await import("@tauri-apps/api/core");
    await invoke("write_clipboard_text", { text });
    return;
  }
  if (typeof navigator === "undefined" || !navigator.clipboard?.writeText) {
    throw new Error("clipboard unavailable");
  }
  await navigator.clipboard.writeText(text);
}

/** Reads the clipboard, reporting whether the read established anything. */
export async function readClipboardText(): Promise<ClipboardRead> {
  try {
    if (isTauriRuntime()) {
      const { invoke } = await import("@tauri-apps/api/core");
      return { readable: true, text: (await invoke<string>("read_clipboard_text")) ?? "" };
    }
    return { readable: true, text: (await navigator.clipboard.readText()) ?? "" };
  } catch {
    return { readable: false };
  }
}

/**
 * The clipboard image as a PNG file, or null when the clipboard holds none.
 * WebKitGTK gives paste events no clipboard images, so on Linux the shell
 * reads the image for the person; elsewhere the paste event carries it.
 */
export async function readClipboardImage(): Promise<File | null> {
  if (!isTauriRuntime() || tauriPlatform() !== TAURI_PLATFORM.LINUX) return null;
  const { invoke } = await import("@tauri-apps/api/core");
  let png: ArrayBuffer;
  try {
    png = await invoke<ArrayBuffer>("read_clipboard_image");
  } catch (error) {
    const code = typeof error === "object" && error !== null ? (error as { code?: unknown }).code : undefined;
    throw new Error(code === "image_too_large" ? "The clipboard image is too large to paste." : "The clipboard image could not be read.");
  }
  return png.byteLength > 0 ? new File([png], "Pasted image.png", { type: "image/png" }) : null;
}
