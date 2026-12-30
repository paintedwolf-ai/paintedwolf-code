import { isSnapshotBuffer, type FileBufferSource } from "../documents/file-buffer-source.ts";
import { outsideFileId } from "./outside-namespace.ts";
import { workerWorkspaceUnavailableError } from "./worker-workspace-unavailable.ts";
import { recoverPickRefusal } from "../../components/git/git-worktree-inspection.ts";
import { bufferReadScope } from "./files-checkout-scope.ts";
import { documentResidency, documentResourceKey, documentOpeningReservation, documentAdmissionBytes, type DocumentReservation, type ResidencyPriority } from "../documents/document-residency.ts";
import { clientIdentity, prepareClientIdentity } from "../../platform/connection/client-identity.ts";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import { isApiErrorCodeSourceOnlyDocument } from "../../api/vocab-groups.generated.ts";
import type { EditorDocument, OpenEditorDocumentRequest, ProjectSourceReadResponse, SourceEncoding } from "../../api/types.ts";
import { API_ERROR_CODE, SOURCE_ENCODING } from "../../api/vocab.generated.ts";
import { isBackendUnreachableError } from "../../platform/connection/request-connectivity.ts";
import { releaseUnclaimedEditorDocument, retainedOpening, type RetainedOpening } from "../documents/editor-document.ts";
import { isWorkerFileBuffer, isLockedImageMime } from "../documents/project-files-buffer-kind.ts";
import type { FileBuffer } from "../documents/files-buffer-state.ts";

export function explicitSourceEncoding(
  encoding: SourceEncoding | null | undefined,
) {
  return encoding === SOURCE_ENCODING.UTF_16LE || encoding === SOURCE_ENCODING.UTF_16BE ? encoding : undefined;
}

type ByteOrder = NonNullable<ReturnType<typeof explicitSourceEncoding>>;
type SourceBuffer = FileBufferSource & Pick<FileBuffer, "encoding" | "path" | "rootId">
  & Partial<Pick<FileBuffer, "fileId" | "worktreeId" | "branchId" | "workspaceKey" | "incarnation">>;
type OpeningBuffer = SourceBuffer & Partial<Pick<FileBuffer, "documentId" | "writable" | "workspaceId">>;

/** Only a fresh choice overrides detection. A remembered choice applies to undecodable bytes. */
async function readWithEncoding(
  encoding: SourceBuffer["encoding"],
  requested: ByteOrder | undefined,
  read: (order?: ByteOrder) => Promise<OpenedFileBufferSource>,
) {
  if (requested) return read(requested);
  const remembered = explicitSourceEncoding(encoding);
  try {
    const opened = await read();
    const { source } = opened;
    if (!remembered || !source.binary || source.over_limit || isLockedImageMime(source.mime)) return opened;
  } catch (error) {
    if (!remembered || !(error instanceof LycaonApiError) || error.code !== API_ERROR_CODE.UNSUPPORTED_ENCODING) throw error;
  }
  return read(remembered);
}

export async function readFileBufferSource(
  client: LycaonClient, projectId: string, buffer: SourceBuffer, sessionId?: string,
) {
  if (isSnapshotBuffer(buffer.source)) throw new Error("Snapshot content comes from its recorded comparison.");
  const opened = await readWithEncoding(buffer.encoding, undefined,
    (order) => readSource(client, projectId, buffer, sessionId, order));
  return opened.source;
}

/** Clear refused window picks, but never retry a bound tab in another checkout. */
function readByPath<T>(projectId: string, buffer: SourceBuffer, read: (ids?: string | readonly string[]) => Promise<T>) {
  if (isWorkerFileBuffer(buffer)) return read();
  const { checkoutId, worktreeIds } = bufferReadScope(projectId, buffer);
  return recoverPickRefusal("read", { projectId, worktreeIds }, (ids) => {
    if (checkoutId && !(typeof ids === "string" ? ids === checkoutId : ids?.includes(checkoutId))) {
      throw new Error("The file’s checkout is no longer available.");
    }
    return read(ids);
  });
}

async function readSource(
  client: LycaonClient, projectId: string, buffer: SourceBuffer, sessionId?: string, encoding?: ByteOrder,
): Promise<OpenedFileBufferSource> {
  if (isSnapshotBuffer(buffer.source)) throw new Error("Snapshot content comes from its recorded comparison.");
  const { path, rootId, workspaceKey, incarnation } = buffer;
  const jobId = buffer.source === "worker_job" ? buffer.jobId : undefined;
  // A worker buffer without a workspaceKey must never fall back to reading the project.
  if (jobId && !workspaceKey) {
    throw workerWorkspaceUnavailableError();
  }
  const isWorker = isWorkerFileBuffer(buffer);
  const source = await readByPath(projectId, buffer, (ids) => client.getProjectSource(projectId, path, {
    ...(workspaceKey ? { workspaceKey, ...(incarnation ? { expectedIncarnation: incarnation } : {}) } : {}),
    rootId: rootId || undefined,
    fileId: isWorker ? undefined : outsideFileId(projectId, buffer),
    sessionId,
    ...(ids ? { worktreeId: ids } : {}),
    decodeAs: encoding,
    includeDeleted: isWorker ? false : Boolean(rootId),
  }));
  return { source };
}

/** The source response and the retained state used to complete its document frame. */
export type OpenedFileBufferSource = {
  source: ProjectSourceReadResponse;
  document?: EditorDocument;
  retained?: RetainedOpening;
  reservation?: DocumentReservation;
  offline?: boolean;
};

/** The source description of a file whose content lives in its host document. */
function documentSource(document: EditorDocument, writable: boolean): ProjectSourceReadResponse {
  return {
    file_id: document.file_id, version_id: "", workspace_id: document.workspace_id, workspace_kind: "project",
    root_id: document.root_id, path: document.path, content: "", over_limit: false, binary: false,
    size_bytes: document.size_bytes, encoding: document.encoding, sha256: document.base_sha256, writable,
  };
}

async function openSourceDocument(
  client: LycaonClient,
  projectId: string,
  request: OpenEditorDocumentRequest,
  sessionId?: string,
  worktreeId?: string | readonly string[],
) {
  const document = worktreeId
    ? await client.openEditorDocument(projectId, request, sessionId, worktreeId)
    : await client.openEditorDocument(projectId, request, sessionId);
  return { source: documentSource(document, !document.checkout_unavailable), document };
}

/** A document for a deleted or unavailable path is the file only while it holds a draft. */
function holdsDraft(document: EditorDocument): boolean {
  if (document.checkout_unavailable) return document.dirty || !!document.held_agent_version_id;
  return !document.absent || document.dirty || !!document.held_agent_version_id;
}

/**
 * The host opens only editable text as a document; any other file is read as source.
 * A deleted path without a draft has no document, and its source read carries the retained deletion.
 */
function isSourceOnly(error: unknown): boolean {
  return error instanceof LycaonApiError && isApiErrorCodeSourceOnlyDocument(error.code);
}

/** One round trip opens an editable file's host document, requesting only missing state. */
export async function openFileBufferSource(client: LycaonClient, projectId: string,
  buffer: OpeningBuffer, sessionId?: string, priority: ResidencyPriority = "foreground", current = () => true, requested?: ByteOrder): Promise<OpenedFileBufferSource> {
  if (isSnapshotBuffer(buffer.source)) throw new Error("Snapshot content comes from its recorded comparison.");
  const reservation = await documentResidency.acquire(documentResourceKey(projectId, buffer), documentOpeningReservation(), priority, current);
  if (!reservation) throw new DOMException("File opening was superseded.", "AbortError");
  try {
    const opened = await readOpenedFileBuffer(client, projectId, buffer, reservation, sessionId, requested);
    if (opened.document) await reservation.expand(documentAdmissionBytes(opened.document.size_bytes, opened.document.crdt_update.length));
    return { ...opened, reservation };
  }
  catch (error) { reservation.release(); throw error; }
}

async function readOpenedFileBuffer(client: LycaonClient, projectId: string,
  buffer: OpeningBuffer, reservation: DocumentReservation, sessionId?: string, requested?: ByteOrder): Promise<OpenedFileBufferSource> {
  const sourceOnly = (order?: ByteOrder) => readSource(client, projectId, buffer, sessionId, order);
  if (isWorkerFileBuffer(buffer) || !buffer.rootId) return readWithEncoding(buffer.encoding, requested, sourceOnly);
  await prepareClientIdentity();
  const retained = await retainedOpening(projectId, { rootId: buffer.rootId, path: buffer.path, documentId: buffer.documentId, branchId: buffer.branchId, workspaceId: buffer.workspaceId }, reservation);
  const fileId = outsideFileId(projectId, buffer);

  const read = async (decode_as?: "utf-16le" | "utf-16be"): Promise<OpenedFileBufferSource> => {
    const openReq = (byDocumentId: boolean): OpenEditorDocumentRequest => ({
      ...(byDocumentId && buffer.documentId ? { document_id: buffer.documentId } : {}),
      ...(fileId ? { file_id: fileId } : { path: buffer.path, root_id: buffer.rootId }),
      client_id: clientIdentity(), ...(decode_as ? { decode_as } : {}), ...(retained?.replica ? { replica: retained.replica } : {}),
    });
    try {
      let opened: Awaited<ReturnType<typeof openSourceDocument>>;
      try {
        opened = buffer.documentId
          ? await openSourceDocument(client, projectId, openReq(true), sessionId, undefined)
          : await readByPath(projectId, buffer, (ids) =>
            openSourceDocument(client, projectId, openReq(true), sessionId, ids));
      } catch (inner) {
        if (buffer.documentId && inner instanceof LycaonApiError && inner.code === API_ERROR_CODE.EDITOR_DOCUMENT_NOT_FOUND) {
          opened = await readByPath(projectId, buffer, (ids) =>
            openSourceDocument(client, projectId, openReq(false), sessionId, ids));
        } else {
          throw inner;
        }
      }
      if (!holdsDraft(opened.document)) {
        void releaseUnclaimedEditorDocument(projectId, opened.document).catch(() => undefined);
        return sourceOnly(decode_as);
      }
      return { ...opened, ...(retained ? { retained } : {}) };
    } catch (error) {
      if (!isSourceOnly(error)) throw error;
      return sourceOnly(decode_as);
    }
  };
  try {
    return await readWithEncoding(buffer.encoding, requested, read);
  } catch (error) {
    if (!isBackendUnreachableError(error) || !retained?.checkpoint) throw error;
    const document = retained.checkpoint.confirmed;
    return { document, offline: true, retained, source: documentSource(document, buffer.writable === true) };
  }
}
