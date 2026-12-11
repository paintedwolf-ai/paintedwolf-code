import { describe, expect, it } from "vitest";
import { editorStateAction, resolveEditorIdentity } from "./editor-identity.ts";

const base = {
  historical: false,
  workerDraft: false,
  deleted: false,
  writable: true as boolean | null,
  preview: false,
  editable: true,
};

describe("editor identity", () => {
  it.each([
    [{ historical: true }, "historical-version", "Restore this version"],
    [{ workerDraft: true }, "worker-draft", "Open current file"],
    [{ deleted: true }, "deleted", "Restore file"],
    [{ writable: false, editable: false }, "read-only-file", "Make editable"],
    [{ preview: true }, "preview", null],
    [{}, "editing", null],
    [{ editable: false }, "editing-error", "Retry editing"],
    [{ editable: false, documentPending: true }, "opening", null],
    [{ editable: false, opening: { status: "opening" } }, "opening", null],
    [{ editable: false, opening: { status: "reconnecting", message: "Offline" } }, "reconnecting", null],
    [{ editable: false, opening: { status: "error", message: "Invalid checkpoint" } }, "editing-error", "Retry editing"],
    [{ editable: false, paused: true }, "editing-paused", null],
    [{ editable: false, overLimit: true }, "large-file", null],
    [{ editable: false, unsupported: true }, "view-only", null],
  ] as const)("resolves %j", (override, identityId, actionLabel) => {
    const identity = resolveEditorIdentity({ ...base, ...override });
    expect(identity.id).toBe(identityId);
    expect(editorStateAction(identity)?.label ?? null).toBe(actionLabel);
  });

  it("uses document identity precedence", () => {
    expect(resolveEditorIdentity({
      ...base,
      historical: true,
      workerDraft: true,
      writable: false,
      preview: true,
    }).id).toBe("historical-version");
    expect(resolveEditorIdentity({
      ...base,
      workerDraft: true,
      writable: false,
      preview: true,
    }).id).toBe("worker-draft");
  });

  it("distinguishes live worker workspace files from Review worker drafts", () => {
    const liveWorker = resolveEditorIdentity({
      ...base,
      workerWorkspace: true,
      workerLabel: "Audit imports",
      writable: false,
      editable: false,
    });
    expect(liveWorker.id).toBe("worker-workspace");
    expect(liveWorker.label).toBe("Audit imports · read-only");
    expect(liveWorker.readOnly).toBe(true);
    expect(editorStateAction(liveWorker)).toBeNull();

    const fallbackWorker = resolveEditorIdentity({
      ...base,
      workerWorkspace: true,
      writable: false,
      editable: false,
    });
    expect(fallbackWorker.id).toBe("worker-workspace");
    expect(fallbackWorker.label).toBe("Worker · read-only");

    const reviewDraft = resolveEditorIdentity({
      ...base,
      workerDraft: true,
      writable: false,
      editable: false,
    });
    expect(reviewDraft.id).toBe("worker-draft");
    expect(reviewDraft.label).toBe("Worker draft");
    expect(editorStateAction(reviewDraft)?.label).toBe("Open current file");
  });
});
