import { createEffect, createSignal, untrack } from "solid-js";
import type { SessionMode } from "../api/types.ts";
import { afterPaint } from "../ui/surface-reveal.ts";
import { launchChipsFromIdea, revokeHomeIdeaAttachment, type HomeIdeaAttachment } from "./idea-attachments.ts";
import type { CompositionRecord } from "./launch/home-launch-model.ts";
import type { CompositionContent } from "./launch/home-launch-state.ts";
import {
  clearCompositionIfUnchanged,
  discardPendingCompositionSave,
  readLaunchBytes,
  saveComposition,
  stageLaunchBytes,
  sweepHomeOutbox,
  type CompositionSaveOutcome,
} from "./launch/home-launches.ts";

function contentOf(record: CompositionRecord): CompositionContent {
  return {
    text: record.text,
    ...(record.mode ? { mode: record.mode } : {}),
    chips: record.chips,
  };
}

/** What Enter hands to the launch: the frozen revision of one composition. */
export type FrozenComposition = {
  compositionId: string;
  compositionRevision: number;
  text: string;
  attachments: HomeIdeaAttachment[];
};

/**
 * The editable Home idea with a persistent identity. Every edit advances its
 * revision and is saved after paint, latest revision last; submission freezes
 * one revision and starts a fresh composition.
 */
export function createHomeComposition(options: { mode: () => SessionMode | undefined }) {
  const [id, setId] = createSignal<string>(crypto.randomUUID());
  const [revision, setRevision] = createSignal(0);
  const [text, setText] = createSignal("");
  const [attachments, setAttachments] = createSignal<HomeIdeaAttachment[]>([]);
  /** Tracks which composition id has local content so an explicit clear only scopes to that draft. */
  let persistedId: string | null = null;
  /** Last confirmed stored content for this draft (updated only on confirmed restore/save). */
  let lastStoredContent: CompositionContent | null = null;
  /** Latest in-flight save content so sequential saves in this window chain their base. */
  let inFlightSave: { id: string; revision: number; content: CompositionContent } | null = null;
  let cancelPendingPaint: (() => void) | undefined;
  let generation = 0;
  const stagedByteIds = new Set<string>();
  const inFlightByteIds = new Set<string>();
  const transferredByteIds = new Set<string>();
  let skipNextEmptySave = false;

  const currentBase = (draftId: string): CompositionContent | null =>
    inFlightSave?.id === draftId ? inFlightSave.content : lastStoredContent;

  const settleSaveOutcome = (
    draftId: string,
    savedRevision: number,
    savedContent: CompositionContent | null,
    outcome: CompositionSaveOutcome,
  ) => {
    if (inFlightSave?.id === draftId && inFlightSave.revision === savedRevision) {
      inFlightSave = null;
    }
    if (outcome.status === "saved") {
      if (untrack(id) === draftId) {
        lastStoredContent = savedContent;
      }
    } else if (outcome.status === "refused" && untrack(id) === draftId && outcome.stored.id === draftId) {
      lastStoredContent = contentOf(outcome.stored);
      setRevision((current) => Math.max(current, outcome.stored.revision));
    }
  };

  const commitSave = (snapshot: CompositionRecord): Promise<CompositionSaveOutcome> => {
    const base = currentBase(snapshot.id);
    const savedContent = contentOf(snapshot);
    inFlightSave = { id: snapshot.id, revision: snapshot.revision, content: savedContent };
    return saveComposition(snapshot, base).then(
      (outcome) => {
        settleSaveOutcome(snapshot.id, snapshot.revision, savedContent, outcome);
        return outcome;
      },
      (err) => {
        if (inFlightSave?.id === snapshot.id && inFlightSave.revision === snapshot.revision) {
          inFlightSave = null;
        }
        throw err;
      },
    );
  };

  const commitClear = (draftId: string, maxRevision: number): Promise<CompositionSaveOutcome> => {
    const expected = currentBase(draftId);
    return saveComposition(null, { id: draftId, maxRevision, expected }).then((outcome) => {
      settleSaveOutcome(draftId, maxRevision, null, outcome);
      return outcome;
    });
  };

  const record = (): CompositionRecord | null => {
    if (!text() && attachments().length === 0) return null;
    return {
      id: id(),
      revision: revision(),
      text: text(),
      ...(options.mode() ? { mode: options.mode() } : {}),
      chips: launchChipsFromIdea(attachments()),
      updatedAt: Date.now(),
    };
  };

  createEffect(() => [text(), attachments(), options.mode()], () => {
    const currentId = untrack(id);
    const currentAttachments = untrack(attachments);
    const hasContent = Boolean(untrack(text)) || currentAttachments.length > 0;
    if (skipNextEmptySave && !hasContent) {
      skipNextEmptySave = false;
      cancelPendingPaint?.();
      cancelPendingPaint = undefined;
      return;
    }
    skipNextEmptySave = false;
    if (!hasContent && persistedId !== currentId) {
      cancelPendingPaint?.();
      cancelPendingPaint = undefined;
      return;
    }
    const nextRevision = untrack(revision) + 1;
    setRevision(nextRevision);
    if (hasContent) persistedId = currentId;
    const pendingFiles = currentAttachments.filter(
      (item): item is Extract<HomeIdeaAttachment, { kind: "web-file" }> =>
        item.kind === "web-file" &&
        !stagedByteIds.has(item.id) &&
        !inFlightByteIds.has(item.id),
    );
    if (pendingFiles.length > 0) {
      cancelPendingPaint?.();
      cancelPendingPaint = undefined;
      for (const item of pendingFiles) inFlightByteIds.add(item.id);
      const snapshotRecord = untrack(record);
      const savedId = snapshotRecord?.id ?? currentId;
      const savedRevision = snapshotRecord?.revision ?? nextRevision;
      const savePromise = snapshotRecord
        ? commitSave(snapshotRecord)
        : commitClear(savedId, savedRevision);
      void savePromise
        .then(async (outcome) => {
          if (outcome.status === "refused") {
            for (const item of pendingFiles) inFlightByteIds.delete(item.id);
            return;
          }
          for (const item of pendingFiles) {
            const stillAttached = untrack(attachments).some((current) => current.id === item.id);
            const transferred = transferredByteIds.has(item.id);
            if (!stillAttached && !transferred) {
              inFlightByteIds.delete(item.id);
              continue;
            }
            try {
              await stageLaunchBytes(item.id, item.file);
              const attachedAfterPut = untrack(attachments).some((current) => current.id === item.id);
              const transferredAfterPut = transferredByteIds.has(item.id);
              if (attachedAfterPut) {
                stagedByteIds.add(item.id);
              } else if (transferredAfterPut) {
                transferredByteIds.delete(item.id);
              } else if (snapshotRecord) {
                // Attachment was genuinely removed while putBlob was in flight; clear only
                // the stored composition if still at or below savedRevision without touching
                // any newer draft waiting to save, then sweep unreferenced bytes.
                void clearCompositionIfUnchanged(savedId, savedRevision, contentOf(snapshotRecord))
                  .then(() => sweepHomeOutbox())
                  .catch(() => undefined);
              }
            } finally {
              inFlightByteIds.delete(item.id);
            }
          }
        })
        .catch(() => {
          // Leave failed IDs out of stagedByteIds so subsequent edits retry cleanly.
          for (const item of pendingFiles) inFlightByteIds.delete(item.id);
        });
      return;
    }
    const effectGeneration = generation;
    const cancel = afterPaint(() => {
      if (cancelPendingPaint === cancel) cancelPendingPaint = undefined;
      if (generation !== effectGeneration) return;
      const snapshot = untrack(record);
      if (snapshot) {
        void commitSave(snapshot).catch(() => undefined);
      } else if (persistedId === currentId) {
        persistedId = null;
        void commitClear(currentId, untrack(revision)).catch(() => undefined);
      }
    });
    cancelPendingPaint = cancel;
    return () => {
      if (cancelPendingPaint === cancel) cancelPendingPaint = undefined;
      cancel();
    };
  }, { defer: true });

  /** Freezes the current revision and starts a new, empty composition. */
  const take = (): FrozenComposition => {
    const currentAttachments = attachments();
    const frozen: FrozenComposition = {
      compositionId: id(),
      compositionRevision: revision(),
      text: text(),
      attachments: currentAttachments,
    };
    const takenBase = currentBase(frozen.compositionId);
    generation++;
    cancelPendingPaint?.();
    cancelPendingPaint = undefined;
    persistedId = null;
    lastStoredContent = null;
    inFlightSave = null;
    discardPendingCompositionSave(frozen.compositionId, frozen.compositionRevision, takenBase);
    for (const item of currentAttachments) {
      if (item.kind === "web-file") transferredByteIds.add(item.id);
    }
    stagedByteIds.clear();
    inFlightByteIds.clear();
    skipNextEmptySave = true;
    setId(crypto.randomUUID());
    setText("");
    setAttachments([]);
    setRevision(0);
    return frozen;
  };

  /** Restores the last saved composition into an empty Home; never sends it. */
  const restore = async (saved: CompositionRecord | undefined, restoreMode?: (mode: SessionMode) => void) => {
    if (!saved || text() || attachments().length > 0) return;
    const restored: HomeIdeaAttachment[] = [];
    for (const chip of saved.chips) {
      if (chip.kind === "bytes") {
        const bytes = await readLaunchBytes(chip.itemId).catch(() => undefined);
        if (bytes) stagedByteIds.add(chip.itemId);
        restored.push(bytes
          ? { id: chip.itemId, kind: "web-file", name: chip.name, file: new File([bytes], chip.name, { type: chip.mime }), mime: chip.mime, byteLength: chip.byteLength }
          : { id: chip.itemId, kind: "reject", name: chip.name, reason: "Choose this file again; its copy was not kept." });
      } else if (chip.kind === "path") {
        restored.push({
          id: chip.itemId, kind: "path", name: chip.name, absolutePath: chip.absolutePath, expected: chip.expected,
          ...(chip.fingerprint ? { fingerprint: chip.fingerprint } : {}),
        });
      } else {
        restored.push({ id: chip.itemId, kind: "reject", name: chip.name, reason: chip.reason });
      }
    }
    if (text() || attachments().length > 0) return;
    persistedId = saved.id;
    lastStoredContent = contentOf(saved);
    inFlightSave = null;
    setId(saved.id);
    setText(saved.text);
    setAttachments(restored);
    setRevision(saved.revision);
    if (saved.mode) restoreMode?.(saved.mode);
  };

  const clearAttachments = () => {
    for (const item of attachments()) revokeHomeIdeaAttachment(item);
    stagedByteIds.clear();
    inFlightByteIds.clear();
    setAttachments([]);
  };

  return { id, revision, text, setText, attachments, setAttachments, clearAttachments, take, restore };
}
