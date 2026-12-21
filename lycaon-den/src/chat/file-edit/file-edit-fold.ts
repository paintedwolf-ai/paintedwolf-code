import { fileEditsFromPart } from "./file-edit-model.ts";
import { outsideHostPath } from "../../files/source/outside-namespace.ts";
import type { FileEditPreview, NavigationTarget } from "../../api/types.ts";
import type { ToolPartView } from "../tool/tool-part-model.ts";
import { sourceChangeFromPresence, type SourceReaderChange } from "../../components/source/reader/source-reader-change.ts";
import { NAVIGATION_ENTRY_KIND } from "../../api/vocab.generated.ts";

/** One write in run order. */
export type FileEditStep = {
  /** Transcript row identity. */
  key: string;
  toolCallId?: string;
  messageId?: string;
  snapshot: FileEditPreview;
  navigationTarget?: NavigationTarget;
  tool: string;
  ts?: string;
};

export type FileEditLineStat = {
  added: number;
  removed: number;
};

/** Whole-file writes to one path and their composed diff. */
export type FileEditFold = {
  path: string;
  /** First-write identity keeps the card mounted. */
  key: string;
  /** First pre-image → last post-image. */
  net: Omit<FileEditPreview, "added" | "removed"> & { added: number | null; removed: number | null };
  steps: FileEditStep[];
};

/** A file's identity within a turn: the same path in two roots or checkouts is two files. */
export function fileEditPathKey(
  snapshot: Pick<FileEditPreview, "root_id" | "path">,
  navigationTarget?: Pick<NavigationTarget, "worktree_id">,
): string {
  const base = snapshot.root_id ? `${snapshot.root_id}\0${snapshot.path}` : snapshot.path;
  const wt = navigationTarget?.worktree_id?.trim();
  return wt ? `${wt}\0${base}` : base;
}

/** Group writes by path, first touch first, and compose each path's range. */
export function foldFileEdits(
  steps: readonly FileEditStep[],
): FileEditFold[] {
  return foldStepsByPath(steps, (_pathKey, pathSteps) => pathSteps[0]!.key);
}

/** Group interval writes by path under a group-scoped key that survives earlier-write prepends. */
export function foldIntervalFileEdits(
  groupKey: string,
  steps: readonly FileEditStep[],
): FileEditFold[] {
  return foldStepsByPath(steps, (pathKey) => `${groupKey}\0${pathKey}`);
}

function foldStepsByPath(
  steps: readonly FileEditStep[],
  keyFor: (pathKey: string, pathSteps: readonly FileEditStep[]) => string,
): FileEditFold[] {
  const order: string[] = [];
  const byPath = new Map<string, FileEditStep[]>();
  for (const step of steps) {
    const path = fileEditPathKey(step.snapshot, step.navigationTarget);
    const existing = byPath.get(path);
    if (existing) {
      existing.push(step);
      continue;
    }
    order.push(path);
    byPath.set(path, [step]);
  }
  return order.map((pathKey) => {
    const pathSteps = byPath.get(pathKey) ?? [];
    return foldFromSteps(pathSteps[0]!.snapshot.path, pathSteps, keyFor(pathKey, pathSteps));
  });
}

function foldFromSteps(
  path: string,
  steps: readonly FileEditStep[],
  key = steps[0]!.key,
): FileEditFold {
  const first = steps[0]!;
  const last = steps[steps.length - 1]!;
  return {
    path,
    key,
    net: {
      ...last.snapshot,
      path,
      before_sha256: first.snapshot.before_sha256,
      created: first.snapshot.created,
      added: steps.length === 1 ? last.snapshot.added : null,
      removed: steps.length === 1 ? last.snapshot.removed : null,
    },
    steps: [...steps],
  };
}

/** Hash input covering the full write chain. */
export function fileEditFoldFingerprint(fold: FileEditFold): string {
  const parts = [fold.net.root_id ?? "", String(fold.net.deleted ?? false), fold.path, fold.net.before_sha256];
  for (const step of fold.steps) {
    parts.push(step.key, step.toolCallId ?? "", step.messageId ?? "", step.snapshot.after_sha256);
  }
  return parts.join("\0");
}

/** One step per file the call edited; a call that edits several files anchors several folds. */
export function fileEditStepsFromPart(part: ToolPartView): FileEditStep[] {
  return fileEditsFromPart(part).map((snapshot, index) => {
    const targets = snapshot.deleted
      ? []
      : snapshot.root_id
        ? part.sourceLocations?.filter(
            (target) =>
              target.entry_kind === NAVIGATION_ENTRY_KIND.FILE &&
              target.root_id === snapshot.root_id &&
              ((Boolean(target.worktree_id || target.worker_id) && target.path === snapshot.path) ||
                (Boolean(target.file_id) &&
                  (target.path === snapshot.path || outsideHostPath(target.path) === snapshot.path))),
          )
        : part.sourceLocations?.filter((target) => {
            if (target.entry_kind !== NAVIGATION_ENTRY_KIND.FILE) return false;
            const checkout = snapshot.checkout;
            if (checkout) {
              return target.worktree_id === checkout.worktree_id &&
                target.root_id === checkout.root_id &&
                target.path === checkout.path;
            }
            return Boolean(target.file_id) && outsideHostPath(target.path) === snapshot.path;
          });
    return {
      key: `${part.id}:${index}`,
      toolCallId: part.toolCallId,
      messageId: part.messageId,
      snapshot,
      navigationTarget: targets?.length === 1 ? targets[0] : undefined,
      tool: part.tool,
    };
  });
}

export function fileEditFoldIsNoop(fold: FileEditFold): boolean {
  return fold.net.before_sha256 === fold.net.after_sha256 && fold.net.created === fold.net.deleted;
}

/** A net range or single write, read from the edit's own presence facts before any reader loads. */
export function fileEditChange(snapshot: { created: boolean; deleted?: boolean }): SourceReaderChange {
  return sourceChangeFromPresence(!snapshot.created, !snapshot.deleted);
}

/** Counts summaries already supplied by the host. A composed range waits for its own summary. */
export function fileEditLineStat(snapshot: { added: number | null; removed: number | null }): FileEditLineStat | null {
  return snapshot.added == null || snapshot.removed == null ? null : { added: snapshot.added, removed: snapshot.removed };
}
