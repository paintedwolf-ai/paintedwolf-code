import { isWorkerFileBuffer } from "../documents/project-files-buffer-kind.ts";
import type { Accessor } from "solid-js";
import type { ViewSelection } from "../../api/types.ts";
import { WORKER_WORKSPACE_STATE } from "../../api/vocab.generated.ts";
import type { FileBuffer } from "../documents/files-buffer-state.ts";
import { mountedFilesEditorView } from "../editor/files-editor-host.ts";
import { editorSelectionRange } from "../editor/files-selection-to-chat.ts";
import { workerWorkspaceDescriptor } from "../source/worker-workspaces.ts";
import { offerViewFacet, type ViewFacet } from "../../shell/view-report.ts";

type TreeEntry = { rootId: string; path: string; kind: string; workspaceKey?: string; incarnation?: string } | null | undefined;

type FilesViewFacetOptions = {
  /** Current selection in a read-only worker text viewer. */
  selection?: ViewSelection;
  /** True when the live worker workspace is no longer ready at the buffer's incarnation. */
  previewStale?: boolean;
  /** Incarnation of the selected worker folder's workspace when not on the entry itself. */
  folderIncarnation?: string;
};

/**
 * What the files stage shows: its editor, read-only worker preview, or diff,
 * and the tree's selected folder (project or worker) while the tree is shown.
 */
export function filesViewFacet(
  buffer: FileBuffer | null | undefined,
  treeShown: boolean,
  entry: TreeEntry,
  options?: FilesViewFacetOptions,
): ViewFacet {
  const facet: ViewFacet = {};
  if (buffer && isWorkerFileBuffer(buffer)) {
    const workspaceKey = buffer.workspaceKey?.trim();
    const incarnation = buffer.incarnation?.trim();
    if (workspaceKey && incarnation && !buffer.workerFault && !options?.previewStale && buffer.rootId && buffer.path) {
      facet.preview = {
        workspace_key: workspaceKey,
        incarnation,
        root_id: buffer.rootId,
        path: buffer.path,
        ...(options?.selection ? { selection: options.selection } : {}),
      };
    }
  } else {
    if (buffer?.kind === "text" && buffer.documentId) facet.editor = { document_id: buffer.documentId };
    else if (buffer?.kind === "diff" && buffer.path) facet.diff = { root_id: buffer.rootId, path: buffer.path };
  }
  if (treeShown && entry?.kind === "folder" && entry.path && entry.path !== ".") {
    const workspaceKey = entry.workspaceKey?.trim();
    if (workspaceKey) {
      const incarnation = entry.incarnation?.trim() || options?.folderIncarnation?.trim();
      if (incarnation) {
        facet.folder = {
          root_id: entry.rootId,
          path: entry.path,
          workspace_key: workspaceKey,
          incarnation,
        };
      }
    } else {
      facet.folder = { root_id: entry.rootId, path: entry.path };
    }
  }
  return facet;
}

export function offerFilesViewFacet(deps: {
  projectId: Accessor<string>;
  displayedBuffer: Accessor<FileBuffer | null | undefined>;
  treeShown: Accessor<boolean>;
  selectedEntry: Accessor<TreeEntry>;
}): void {
  offerViewFacet(deps.projectId, () => {
    const projectId = deps.projectId();
    const buffer = deps.displayedBuffer();
    const treeShown = deps.treeShown();
    const entry = deps.selectedEntry();
    let selection: ViewSelection | undefined;
    if (buffer && isWorkerFileBuffer(buffer) && buffer.kind === "text") {
      const view = mountedFilesEditorView(projectId, buffer.key);
      if (view) {
        const range = editorSelectionRange(view);
        selection = { start_line: range.startLine, end_line: range.endLine, cursor: range.empty };
      }
    }
    const previewDescriptor =
      buffer && isWorkerFileBuffer(buffer) && buffer.workspaceKey
        ? workerWorkspaceDescriptor(projectId, buffer.workspaceKey)
        : undefined;
    const previewStale = Boolean(
      previewDescriptor &&
        (previewDescriptor.state !== WORKER_WORKSPACE_STATE.READY ||
          (previewDescriptor.incarnation &&
            buffer?.incarnation &&
            previewDescriptor.incarnation !== buffer.incarnation)),
    );
    const folderIncarnation =
      treeShown && entry?.kind === "folder" && entry.workspaceKey
        ? workerWorkspaceDescriptor(projectId, entry.workspaceKey)?.incarnation
        : undefined;
    return filesViewFacet(buffer, treeShown, entry, { selection, previewStale, folderIncarnation });
  });
}
