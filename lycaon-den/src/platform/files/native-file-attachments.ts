/** Pick Linux desktop attachments through the portal to avoid WebKitGTK's in-process chooser. */

import { TAURI_PLATFORM } from "../../../shared/shell-vocabulary.generated.ts";
import { isTauriRuntime, tauriPlatform } from "../runtime.ts";
import { nativePathDialog, type NativePick } from "./native-path-dialog.ts";

const DEFAULT_MAX_BYTES = 32 * 1024 * 1024;

type PickedFileBytes = {
  name: string;
  bytes: number[];
};

export class NativeFileReadError extends Error {
  readonly code: "too_large" | "read_failed";
  readonly limitBytes?: number;

  constructor(code: "too_large" | "read_failed", message: string, limitBytes?: number) {
    super(message);
    this.name = "NativeFileReadError";
    this.code = code;
    this.limitBytes = limitBytes;
  }
}

function asNativeFileReadError(error: unknown): NativeFileReadError | null {
  if (typeof error !== "object" || error === null) return null;
  const record = error as Record<string, unknown>;
  if (typeof record.code !== "string" || typeof record.message !== "string") return null;
  const code = record.code === "too_large" ? "too_large" : "read_failed";
  const limitBytes = typeof record.limit_bytes === "number" ? record.limit_bytes : undefined;
  return new NativeFileReadError(code, record.message, limitBytes);
}

const EXT_MIME: Record<string, string> = {
  png: "image/png",
  jpg: "image/jpeg",
  jpeg: "image/jpeg",
  gif: "image/gif",
  webp: "image/webp",
  bmp: "image/bmp",
  svg: "image/svg+xml",
  pdf: "application/pdf",
  txt: "text/plain",
  md: "text/markdown",
  markdown: "text/markdown",
  json: "application/json",
  csv: "text/csv",
  html: "text/html",
  xml: "application/xml",
  yaml: "application/yaml",
  yml: "application/yaml",
  mp4: "video/mp4",
  mov: "video/quicktime",
  webm: "video/webm",
};

function inferMimeFromFilename(name: string): string {
  const dot = name.lastIndexOf(".");
  if (dot <= 0 || dot === name.length - 1) return "";
  const ext = name.slice(dot + 1).toLowerCase();
  return EXT_MIME[ext] ?? "";
}

/**
 * On Linux Tauri (under `pw-launch`), WebKitGTK's in-process `<input type="file">`
 * triggers `GtkFileChooserDialog` inside the protected mount namespace, where
 * `glycin`/`bwrap` SVG icon loading aborts with SIGABRT. Route through the
 * brokered `org.freedesktop.portal.FileChooser` (`pick_paths`/`pick_path`) instead.
 */
export function shouldUseNativeFileAttachmentPicker(): boolean {
  return isTauriRuntime() && tauriPlatform() === TAURI_PLATFORM.LINUX;
}

let multiPickInFlight = false;

/**
 * Opens the native file chooser and redeems each selected file's single-use
 * read grant into a standard `File` object. Returns `null` on cancellation.
 */
export async function pickNativeAttachmentFiles(options: {
  title: string;
  multiple: boolean;
  maxBytes?: number;
}): Promise<File[] | null> {
  const maxBytes = options.maxBytes ?? DEFAULT_MAX_BYTES;
  let picks: NativePick[];
  if (options.multiple) {
    if (multiPickInFlight) return null;
    multiPickInFlight = true;
    try {
      const { invoke } = await import("@tauri-apps/api/core");
      const raw = await invoke<NativePick[]>("pick_paths", {
        options: { title: options.title, filter: null },
      });
      picks = Array.isArray(raw) ? raw.filter((p) => typeof p?.path === "string" && p.path.trim()) : [];
    } finally {
      multiPickInFlight = false;
    }
  } else {
    const single = await nativePathDialog(options.title, { kind: "file" });
    picks = single ? [single] : [];
  }

  if (picks.length === 0) return null;

  const { invoke } = await import("@tauri-apps/api/core");
  const files: File[] = [];
  for (const pick of picks) {
    if (!pick.grant) {
      throw new Error("Selected file did not include a read grant");
    }
    let read: PickedFileBytes;
    try {
      read = await invoke<PickedFileBytes>("read_picked_file", {
        grant: pick.grant,
        maxBytes,
      });
    } catch (error) {
      const typed = asNativeFileReadError(error);
      if (typed) throw typed;
      throw error;
    }
    const payload = Uint8Array.from(read.bytes);
    files.push(
      new File([payload], read.name, {
        type: inferMimeFromFilename(read.name),
      }),
    );
  }
  return files;
}
