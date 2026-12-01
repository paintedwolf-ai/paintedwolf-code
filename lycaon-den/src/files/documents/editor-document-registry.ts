import { createStore } from "solid-js";
import type { EditorDocumentState } from "./editor-document.ts";

export function createEditorDocumentRegistry() {
  const current = new Map<string, EditorDocumentState>();
  const [published, publish] = createStore<Record<string, EditorDocumentState>>({}, { shallow: true });

  function read(documentId: string): EditorDocumentState | undefined {
    void published[documentId];
    return current.get(documentId);
  }

  return {
    read,
    values(): EditorDocumentState[] {
      Reflect.ownKeys(published);
      return Array.from(current.values(), (document) => {
        void published[document.documentId];
        return document;
      });
    },
    write(document: EditorDocumentState): boolean {
      const id = document.documentId;
      const previous = current.get(id);
      if (previous && previous.revision > document.revision) return false;
      // Replica observers can synchronously ask for the projection they just received.
      current.set(id, document);
      publish((draft) => {
        draft[id] = document;
      });
      return true;
    },
    remove(documentId: string): void {
      current.delete(documentId);
      publish((draft) => {
        delete draft[documentId];
      });
    },
    clear(): void {
      current.clear();
      publish(() => ({}));
    },
  };
}
