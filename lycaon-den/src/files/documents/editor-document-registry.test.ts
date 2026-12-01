import { createEffect, createRoot, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { createEditorDocumentRegistry } from "./editor-document-registry.ts";
import type { EditorDocumentState } from "./editor-document.ts";

function document(documentId: string, revision: number): EditorDocumentState {
  return {
    projectId: "project",
    workspaceId: "workspace",
    branchId: "worktree:review",
    documentId,
    fileId: "file",
    rootId: "root",
    path: "notes.md",
    localGeneration: 0,
    dirty: false,
    baseSha256: "base",
    encoding: "utf-8",
    sizeBytes: 10,
    eol: "lf",
    baseEol: "lf",
    mixedEol: false,
    baseMixedEol: false,
    revision,
    diverged: false,
    absent: false,
    heldAgentVersionId: null,
    secretScreenStatus: "complete",
    synchronization: "accepted",
    pending: 0,
    epoch: 1,
    participants: 0,
    participantIds: [],
    resolving: false,
    editingBlock: null,
    refusal: null,
  };
}

describe("editor document registry", () => {
  it("publishes current checkout and refusal status before effects flush", () => {
    const registry = createEditorDocumentRegistry();
    const changed = vi.fn();
    const dispose = createRoot((dispose) => {
      createEffect(
        () => registry.read("doc"),
        (current) => {
          changed(current);
        },
      );
      return dispose;
    });
    try {
      flush();
      expect(changed).toHaveBeenCalledExactlyOnceWith(undefined);
      changed.mockClear();

      const initial = document("doc", 2);
      expect(registry.write(initial)).toBe(true);
      expect(registry.read("doc")).toBe(initial);
      expect(registry.write({ ...initial, revision: 1, workspaceId: "old-checkout" })).toBe(false);
      expect(registry.read("doc")?.workspaceId).toBe("workspace");
      flush();
      expect(changed).toHaveBeenCalledExactlyOnceWith(initial);
      changed.mockClear();

      const refused = { ...initial, refusal: "The checkout is unavailable." };
      expect(registry.write(refused)).toBe(true);
      expect(registry.read("doc")).toBe(refused);
      flush();
      expect(changed).toHaveBeenCalledExactlyOnceWith(refused);
      changed.mockClear();

      const accepted = { ...initial, revision: 3 };
      expect(registry.write(accepted)).toBe(true);
      expect(registry.read("doc")?.refusal).toBeNull();
      flush();
      expect(changed).toHaveBeenCalledExactlyOnceWith(accepted);
    } finally {
      dispose();
    }
  });

  it("observes document addition and removal with independent keyed readers", () => {
    const registry = createEditorDocumentRegistry();
    const membershipChanged = vi.fn();
    const firstChanged = vi.fn();
    const dispose = createRoot((dispose) => {
      createEffect(
        () => registry.values().map((state) => state.documentId),
        (ids) => {
          membershipChanged(ids);
        },
      );
      createEffect(
        () => registry.read("first"),
        (first) => {
          firstChanged(first);
        },
      );
      return dispose;
    });
    try {
      const first = document("first", 1);
      registry.write(first);
      flush();
      expect(firstChanged).toHaveBeenCalledExactlyOnceWith(first);
      expect(membershipChanged).toHaveBeenCalledExactlyOnceWith(["first"]);
      membershipChanged.mockClear();

      registry.write(document("second", 1));
      expect(registry.values().map((state) => state.documentId)).toEqual(["first", "second"]);
      flush();
      expect(firstChanged).toHaveBeenCalledTimes(1);
      expect(membershipChanged).toHaveBeenCalledExactlyOnceWith(["first", "second"]);
      membershipChanged.mockClear();

      registry.remove("first");
      expect(registry.read("first")).toBeUndefined();
      flush();
      expect(firstChanged).toHaveBeenLastCalledWith(undefined);
      expect(membershipChanged).toHaveBeenCalledExactlyOnceWith(["second"]);
      membershipChanged.mockClear();

      registry.clear();
      expect(registry.values()).toEqual([]);
      flush();
      expect(membershipChanged).toHaveBeenCalledExactlyOnceWith([]);
    } finally {
      dispose();
    }
  });
});
