import { createEffect, createMemo, createSignal } from "solid-js";
import { editorRevealInTreePref } from "../../settings/editor/editor-prefs.ts";
import { hasFilesTreeAddress } from "./files-tree-reveal.ts";
import type { FilesTreeEntrySelection } from "./files-tree-context.ts";
import type { FilesScope } from "../components/files-scope.ts";

type FilesSelectionOptions = Pick<FilesScope, "filesRoots" | "state"> & {
  setFilterQuery: (query: string) => unknown;
};

export function createFilesSelection(options: FilesSelectionOptions) {
  const { filesRoots, state, setFilterQuery } = options;
  const [selectedEntry, setSelectedEntry] =
    createSignal<FilesTreeEntrySelection | null>(null);
  let initialRootSelectionEstablished = false;
  createEffect(() => ({
    rootId: filesRoots()[0]?.id,
    hasSelection: Boolean(state().activeKey || selectedEntry()),
  }), ({ rootId, hasSelection }) => {
    if (!rootId || initialRootSelectionEstablished) return;
    initialRootSelectionEstablished = true;
    if (!hasSelection) setSelectedEntry({ rootId, path: ".", kind: "folder" });
  });
  const selectedFolderContext = createMemo(() => {
    const selection = selectedEntry();
    if (selection?.kind !== "folder") return null;
    const root = filesRoots().find((entry) => entry.id === selection.rootId);
    return root ? { root, path: selection.path } : null;
  });
  const selectedProjectRoot = createMemo(() => {
    const selection = selectedFolderContext();
    return selection?.path === "." ? selection.root : null;
  });
  const selectedFolder = createMemo(() => {
    const selection = selectedFolderContext();
    return selection && selection.path !== "." ? selection : null;
  });
  let selectedAimRevision = -1;
  createEffect(() => {
    if (!editorRevealInTreePref()) return;
    const { aimRevision, pendingKey, activeKey, byKey } = state();
    const key = pendingKey ?? activeKey;
    const buffer = key ? byKey[key] : undefined;
    const address = buffer && hasFilesTreeAddress(buffer) ? { rootId: buffer.rootId, path: buffer.path } : undefined;
    return { revision: aimRevision, address };
  }, (aim) => {
    if (!aim) {
      selectedAimRevision = -1;
      return;
    }
    if (aim.revision === selectedAimRevision) return;
    selectedAimRevision = aim.revision;
    if (!aim.address) return;
    setFilterQuery("");
    setSelectedEntry({ ...aim.address, kind: "file" });
  });
  return { selectedEntry, setSelectedEntry, selectedProjectRoot, selectedFolder };
}
