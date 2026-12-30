/** A routed visit retains the exact editor line it came from. */
import { createSignal } from "solid-js";
import { revealFilesBuffer } from "../documents/project-files-buffers.ts";
import type { JumpEntry } from "../history/jump-history.ts";
import { openSourceLocation } from "../../platform/navigation/open-source.ts";
import { exactRootAddress } from "../../api/project-path.ts";

export type SourceReturn = JumpEntry & { projectId: string };
let currentReturn: SourceReturn | null = null;
const [returnVersion, bumpReturnVersion] = createSignal(0);

export function sourceReturn(): SourceReturn | null {
  returnVersion();
  return currentReturn;
}

export function rememberSourceReturn(entry: SourceReturn): void {
  if (currentReturn === entry) return;
  currentReturn = entry;
  bumpReturnVersion(value => value + 1);
}

export function clearSourceReturn(): void {
  if (!currentReturn) return;
  currentReturn = null;
  bumpReturnVersion(value => value + 1);
}

export async function returnToSource(): Promise<boolean> {
  const entry = currentReturn;
  if (!entry) return false;
  if (revealFilesBuffer(entry.projectId, entry.bufferKey, entry.line)) {
    clearSourceReturn();
    return true;
  }
  const result = await openSourceLocation({
    projectId: entry.projectId,
    address: exactRootAddress(entry.rootId, entry.path),
    line: entry.line,
    intent: "transient",
  });
  const opened = result.status === "opened-in-app";
  if (currentReturn !== entry) return false;
  if (opened) clearSourceReturn();
  return opened;
}
