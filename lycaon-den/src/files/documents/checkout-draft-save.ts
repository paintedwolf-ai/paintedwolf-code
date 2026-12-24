import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { SourceEncoding } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import type { EolKind } from "../../components/source/editor/eol.ts";
import type { FileBufferKey } from "../components/project-files-model.ts";
import { filesBufferText, projectFilesState } from "./files-buffer-state.ts";
import { closeFilesBuffer, openFilesBuffer } from "./project-files-buffer-lifecycle.ts";

const EMPTY_SHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";

const hasCode = (error: unknown, code: string) => error instanceof LycaonApiError && error.code === code;

/** A file in a checkout other than the one a draft was opened from. */
export type CheckoutDestination = { rootId: string; path: string; worktreeId?: string };

/** What a draft puts there, and the version that it was written against. */
type CheckoutDraft = { text: string; eol: EolKind; encoding: SourceEncoding; baseSha256: string };

/**
 * Writes a draft over the version it names, or as a new file, and opens the
 * result in place of the draft's tab. Any other version there is a write
 * conflict and stays as it is.
 */
export async function saveDraftToCheckout(args: {
  client: LycaonClient;
  projectId: string;
  sessionId?: string;
  key: FileBufferKey;
  destination: CheckoutDestination;
  draft: CheckoutDraft;
}): Promise<FileBufferKey> {
  const { client, projectId, sessionId, destination, draft } = args;
  const reviewed = filesBufferText(projectFilesState(projectId).byKey[args.key]!);
  const write = (baseSha256: string) => client.replaceProjectSource(projectId, {
    operation_id: crypto.randomUUID(),
    root_id: destination.rootId,
    path: destination.path,
    content: draft.eol === "crlf" ? draft.text.replaceAll("\n", "\r\n") : draft.text,
    encoding: draft.encoding,
    base_sha256: baseSha256,
  }, sessionId, destination.worktreeId);
  let path: string;
  try {
    path = (await write(draft.baseSha256)).path;
  } catch (error) {
    if (!hasCode(error, API_ERROR_CODE.SOURCE_NOT_FOUND)) throw error;
    let base = EMPTY_SHA256;
    try {
      await client.createProjectSourceEntry(projectId, {
        operation_id: crypto.randomUUID(), path: destination.path, kind: "file", root_id: destination.rootId,
      }, sessionId, destination.worktreeId);
    } catch (appeared) {
      if (!hasCode(appeared, API_ERROR_CODE.SOURCE_ALREADY_EXISTS)) throw appeared;
      base = draft.baseSha256;
    }
    path = (await write(base)).path;
  }
  const state = projectFilesState(projectId);
  const buffer = state.byKey[args.key];
  const saved = openFilesBuffer(projectId, {
    rootId: destination.rootId,
    rootLabel: buffer?.rootLabel ?? "",
    path: path || destination.path,
    intent: "permanent",
    ...(destination.worktreeId ? { worktreeId: destination.worktreeId } : { branchId: state.rootCheckouts[destination.rootId]?.branchId }),
  });
  // Text typed during the save is not in the file, so its tab stays.
  if (buffer && filesBufferText(buffer) === reviewed) void closeFilesBuffer(projectId, args.key, { discardDraft: true });
  return saved;
}
