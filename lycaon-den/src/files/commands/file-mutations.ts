import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import { isApiErrorCodeFileChanged } from "../../api/vocab-groups.generated.ts";
import type {
  SourceCommitRestoreResponse,
  SourceComparisonRestoreResponse,
  SourceComparisonSelector,
  SourceEncoding,
  SourceTip,
  SourceVersionRestoreResponse,
} from "../../api/types.ts";
import { SOURCE_TIP_STATE } from "../../api/vocab.generated.ts";
import { fileBasename } from "../review/review-model.ts";

/** A retained state of a file, and the state it replaces. */
export type FileVersionTarget = {
  versionId: string;
  fileId: string;
  rootId: string;
  path: string;
  base: SourceTip;
};

type FileMutationFailure =
  | { ok: false; conflict: true }
  | { ok: false; conflict: false; error: string };

/** A restored file and the version that undoes the restore. */
export type FileMutationOutcome =
  | { ok: true; undo: FileVersionTarget; label: string }
  | FileMutationFailure;

type FilePutResult =
  | { ok: true; sha256: string }
  | FileMutationFailure;

export async function writeFileContent(
  client: LycaonClient,
  projectId: string,
  args: {
    rootId: string;
    path: string;
    content: string;
    encoding: SourceEncoding;
    baseSha256: string;
  },
  sessionId?: string,
): Promise<FilePutResult> {
  try {
    const res = await client.replaceProjectSource(
      projectId,
      {
        operation_id: crypto.randomUUID(),
        path: args.path,
        root_id: args.rootId,
        content: args.content,
        encoding: args.encoding,
        base_sha256: args.baseSha256,
      },
      sessionId,
    );
    return { ok: true, sha256: res.sha256 };
  } catch (err) {
    return fileMutationError(err, "File update failed");
  }
}

export function fileMutationError(
  err: unknown,
  fallback: string,
): FileMutationFailure {
  if (err instanceof LycaonApiError && isApiErrorCodeFileChanged(err.code)) return { ok: false, conflict: true };
  return {
    ok: false,
    conflict: false,
    error: err instanceof Error ? err.message : fallback,
  };
}

async function restored(
  request: Promise<SourceVersionRestoreResponse | SourceCommitRestoreResponse | SourceComparisonRestoreResponse>,
  label: (name: string) => string,
  fallback: string,
): Promise<FileMutationOutcome> {
  try {
    const response = await request;
    return {
      ok: true,
      undo: {
        versionId: response.previous_version_id,
        fileId: response.file_id,
        rootId: response.root_id,
        path: response.path,
        base: response.state === SOURCE_TIP_STATE.CONTENT
          ? { state: "content", sha256: response.sha256 }
          : { state: "absent" },
      },
      label: label(fileBasename(response.path)),
    };
  } catch (err) {
    return fileMutationError(err, fallback);
  }
}

export function restoreFileVersion(
  client: LycaonClient,
  projectId: string,
  target: FileVersionTarget,
  sessionId?: string,
  label = (name: string) => `Restored ${name}`,
): Promise<FileMutationOutcome> {
  return restored(client.restoreProjectSourceVersion(
    projectId,
    target.versionId,
    {
      operation_id: crypto.randomUUID(),
      file_id: target.fileId,
      root_id: target.rootId,
      path: target.path,
      base: target.base,
    },
    sessionId,
  ), label, "Could not restore this version.");
}

export type CommitRestoreTarget = {
  commit: string;
  fileId: string;
  rootId: string;
  path: string;
  sourcePath: string;
  blobOid: string;
  base: SourceTip;
};

/** Restores the file's bytes as one commit holds them, from the repository
 * object store, verified by the host before anything is written. */
export function restoreCommitState(
  client: LycaonClient,
  projectId: string,
  target: CommitRestoreTarget,
  sessionId?: string,
): Promise<FileMutationOutcome> {
  return restored(client.restoreProjectSourceCommitState(
    projectId,
    target.commit,
    {
      operation_id: crypto.randomUUID(),
      file_id: target.fileId,
      root_id: target.rootId,
      path: target.path,
      source_path: target.sourcePath,
      blob_oid: target.blobOid,
      base: target.base,
    },
    sessionId,
  ), (name) => `Restored ${name} from commit ${target.commit.slice(0, 7)}`, "Could not restore this commit's bytes.");
}

export type ComparisonRestoreTarget = {
  comparison: SourceComparisonSelector;
  rootId: string;
  path: string;
  base: SourceTip;
};

/** Makes the start of a comparison the working file; the host reads its bytes. */
export function restoreComparisonStart(
  client: LycaonClient,
  projectId: string,
  target: ComparisonRestoreTarget,
  sessionId?: string,
): Promise<FileMutationOutcome> {
  return restored(client.restoreProjectSourceComparison(
    projectId,
    {
      operation_id: crypto.randomUUID(),
      root_id: target.rootId,
      path: target.path,
      comparison: target.comparison,
      base: target.base,
    },
    sessionId,
  ), (name) => `Reverted ${name}`, "Could not revert the file.");
}
