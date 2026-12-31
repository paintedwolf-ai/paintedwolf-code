import { filesBufferBase } from "../documents/files-buffer-state.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { SourceFileVersion, SourceTip } from "../../api/types.ts";
import {
  SOURCE_CAPTURE_STATE,
  SOURCE_CONTENT_AVAILABILITY,
  SOURCE_TIP_STATE,
  SOURCE_VERSION_STATE,
} from "../../api/vocab.generated.ts";
import type { FileBuffer } from "../documents/files-buffer-state.ts";
import type { FileHistoryCommit } from "./file-history-model.ts";
import {
  versionAfterSide,
  type FileVersionHistory,
  type FileVersionView,
} from "./file-version.ts";
import {
  type FileMutationOutcome,
  type FileUndo,
  restoreCommitState,
  restoreFileVersion,
} from "../commands/file-mutations.ts";
import { fileBasename } from "../review/review-model.ts";
import { resolveBufferWriteTarget, UNKNOWN_CHECKOUT_WRITE_ERROR, type CheckoutWriteTarget } from "../source/files-checkout-scope.ts";
import { isOutsideRoot } from "../source/outside-namespace.ts";
import { sourceContentNotice } from "../source/source-content-availability.ts";

function fileVersionIsRestorable(version: FileVersionView): boolean {
  switch (version.availability) {
    case SOURCE_CONTENT_AVAILABILITY.AVAILABLE:
    case SOURCE_CONTENT_AVAILABILITY.ABSENT:
    case SOURCE_CONTENT_AVAILABILITY.BINARY:
      return true;
    case SOURCE_CONTENT_AVAILABILITY.DIRECTORY:
    case SOURCE_CONTENT_AVAILABILITY.UNAVAILABLE:
    case SOURCE_CONTENT_AVAILABILITY.NOT_CAPTURED:
    case SOURCE_CONTENT_AVAILABILITY.UNRESOLVED:
      return false;
  }
}

function currentTipForVersionRestore(
  buffer: Pick<FileBuffer, "baseSha256" | "deleted">,
  history: FileVersionHistory,
): SourceTip | null {
  const sha256 = buffer.baseSha256?.trim() ?? "";
  if (sha256) return { state: "content", sha256 };
  if (buffer.deleted || history.current?.state === SOURCE_TIP_STATE.ABSENT) return { state: "absent" };
  return null;
}

/** A file tab's own past version offers Restore; a comparison preview tab never does. */
export function versionRestoreOffered(
  buffer: Pick<FileBuffer, "kind" | "diffPreview">,
  version: FileVersionView | null | undefined,
): boolean {
  return version != null && !(buffer.kind === "diff" && buffer.diffPreview != null);
}

export function versionRestoreDisabledReason(args: {
  projectId: string;
  buffer: FileBuffer;
  history: FileVersionHistory;
  version: FileVersionView;
  restoring: boolean;
}): string | null {
  if (isOutsideRoot(args.projectId, args.buffer.rootId)) {
    return "Outside files cannot be restored from version history.";
  }
  if (args.restoring) return "Restoring this version…";
  if (args.buffer.dirty) {
    return "Save or discard the current draft before restoring a version.";
  }
  if (!fileVersionIsRestorable(args.version)) {
    return sourceContentNotice(versionAfterSide(args.version))?.message ??
      "Exact content for this version is unavailable.";
  }
  const current = currentTipForVersionRestore(args.buffer, args.history);
  if (!current || !args.buffer.fileId) {
    return "Reload the working file before restoring a version.";
  }
  if (current.state === SOURCE_TIP_STATE.ABSENT && args.version.availability === SOURCE_CONTENT_AVAILABILITY.ABSENT) {
    return "This version already matches the working file.";
  }
  if (
    current.state === SOURCE_TIP_STATE.CONTENT &&
    args.version.availability !== SOURCE_CONTENT_AVAILABILITY.ABSENT &&
    args.version.sha256 != null &&
    current.sha256 === args.version.sha256
  ) {
    return "This version already matches the working file.";
  }
  return null;
}

/** Returns why a listed state cannot be restored. */
export function listedRestoreDisabledReason(args: {
  projectId: string;
  buffer: FileBuffer;
  history: FileVersionHistory;
  restoring: boolean;
  row:
    | { kind: "version"; version: SourceFileVersion }
    | { kind: "commit"; entry: FileHistoryCommit };
}): string | null {
  if (isOutsideRoot(args.projectId, args.buffer.rootId)) {
    return "Outside files cannot be restored from version history.";
  }
  if (args.restoring) return "Restoring…";
  if (args.buffer.dirty) {
    return "Save or discard the current draft before restoring.";
  }
  const current = currentTipForVersionRestore(args.buffer, args.history);
  if (!current || !args.buffer.fileId) {
    return "Reload the working file before restoring.";
  }
  if (args.row.kind === "commit") {
    if (!args.row.entry.commit.blob_oid) {
      return "This commit removed the file; restore the state before it instead.";
    }
    return null;
  }
  const version = args.row.version;
  if (version.state !== SOURCE_VERSION_STATE.CONTENT && version.state !== SOURCE_VERSION_STATE.ABSENT) {
    return "Exact content for this version is unavailable.";
  }
  if (
    version.state === SOURCE_TIP_STATE.CONTENT && version.capture_state !== SOURCE_CAPTURE_STATE.STORED &&
    !version.git_change
  ) {
    return "Exact content for this version is unavailable.";
  }
  if (current.state === SOURCE_TIP_STATE.ABSENT && version.state === SOURCE_TIP_STATE.ABSENT) {
    return "This version already matches the working file.";
  }
  if (
    current.state === SOURCE_TIP_STATE.CONTENT && version.state === SOURCE_TIP_STATE.CONTENT &&
    version.content_sha256 !== "" && current.sha256 === version.content_sha256
  ) {
    return "This version already matches the working file.";
  }
  return null;
}

/** Restores a retained version by id: a listed row, the selected version, or the state a deletion removed. */
export async function restoreRetainedVersion(args: {
  client: LycaonClient;
  projectId: string;
  sessionId?: string;
  buffer: FileBuffer;
  history: FileVersionHistory;
  versionId: string;
}): Promise<FileMutationOutcome> {
  const base = currentTipForVersionRestore(args.buffer, args.history);
  if (!base || !args.buffer.fileId) {
    return {
      ok: false,
      conflict: false,
      error: "Reload the working file before restoring.",
    };
  }
  const checkout = resolveBufferWriteTarget(args.projectId, args.buffer);
  if (!checkout) {
    return { ok: false, conflict: false, error: UNKNOWN_CHECKOUT_WRITE_ERROR };
  }
  const result = await restoreFileVersion(
    args.client,
    args.projectId,
    {
      versionId: args.versionId,
      fileId: args.buffer.fileId,
      rootId: args.buffer.rootId,
      path: args.buffer.path,
      base,
      checkout,
    },
    args.sessionId,
  );
  if (!result.ok) return result;
  const response = result.response;
  const restored: SourceTip = response.state === SOURCE_TIP_STATE.CONTENT
    ? { state: "content", sha256: response.sha256 }
    : { state: "absent" };
  const undo: FileUndo | undefined = response.previous_version_id
    ? {
        kind: "version",
        versionId: response.previous_version_id,
        fileId: response.file_id,
        rootId: response.root_id,
        path: response.path,
        base: restored,
        checkout,
      }
    : restoreUndoWithoutVersion(args.buffer, base, restored, checkout);
  return {
    ok: true,
    undo,
    label: `Restored ${fileBasename(response.path)} from version history`,
  };
}

/** Restores a listed commit from verified object bytes. */
export async function restoreListedCommit(args: {
  client: LycaonClient;
  projectId: string;
  sessionId?: string;
  buffer: FileBuffer;
  history: FileVersionHistory;
  entry: FileHistoryCommit;
}): Promise<FileMutationOutcome> {
  const base = currentTipForVersionRestore(args.buffer, args.history);
  const blobOid = args.entry.commit.blob_oid ?? "";
  if (!base || !args.buffer.fileId || !blobOid) {
    return {
      ok: false,
      conflict: false,
      error: "Reload the working file before restoring.",
    };
  }
  const checkout = resolveBufferWriteTarget(args.projectId, args.buffer);
  if (!checkout) {
    return { ok: false, conflict: false, error: UNKNOWN_CHECKOUT_WRITE_ERROR };
  }
  const result = await restoreCommitState(
    args.client,
    args.projectId,
    {
      commit: args.entry.commit.commit,
      fileId: args.buffer.fileId,
      rootId: args.buffer.rootId,
      path: args.buffer.path,
      sourcePath: args.entry.commit.source_path,
      blobOid,
      base,
      checkout,
    },
    args.sessionId,
  );
  if (!result.ok) return result;
  const response = result.response;
  const restored: SourceTip = response.state === SOURCE_TIP_STATE.CONTENT
    ? { state: "content", sha256: response.sha256 }
    : { state: "absent" };
  const undo: FileUndo | undefined = response.previous_version_id
    ? {
        kind: "version",
        versionId: response.previous_version_id,
        fileId: response.file_id,
        rootId: response.root_id,
        path: response.path,
        base: restored,
        checkout,
      }
    : restoreUndoWithoutVersion(args.buffer, base, restored, checkout);
  return {
    ok: true,
    undo,
    label: `Restored ${fileBasename(response.path)} from commit ${response.commit.slice(0, 7)}`,
  };
}

function restoreUndoWithoutVersion(
  buffer: FileBuffer,
  base: SourceTip,
  restored: SourceTip,
  checkout: CheckoutWriteTarget,
): FileUndo | undefined {
  if (base.state === SOURCE_TIP_STATE.ABSENT) {
    const sha = restored.state === SOURCE_TIP_STATE.CONTENT ? restored.sha256?.trim() : "";
    if (!sha) return undefined;
    return {
      kind: "delete",
      rootId: buffer.rootId,
      path: buffer.path,
      baseSha256: sha,
      checkout,
    };
  }
  if (!buffer.encoding) {
    return undefined;
  }
  if (restored.state === SOURCE_TIP_STATE.ABSENT) {
    return {
      kind: "create",
      rootId: buffer.rootId,
      path: buffer.path,
      content: filesBufferBase(buffer),
      encoding: buffer.encoding,
      checkout,
    };
  }
  return {
    kind: "put",
    rootId: buffer.rootId,
    path: buffer.path,
    content: filesBufferBase(buffer),
    encoding: buffer.encoding,
    baseSha256: restored.sha256 ?? "",
    checkout,
  };
}
