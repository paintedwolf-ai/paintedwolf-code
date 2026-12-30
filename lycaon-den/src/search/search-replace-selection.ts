import type {
  SearchReplaceSkipReason,
  SearchReplaceApplyFile,
  SearchReplaceFilePreview,
  SearchReplacePreviewRequest,
} from "../api/types.ts";
import { SKIP_REASON_LABELS } from "./search-replace-skip-reason.generated.ts";

export type ReplaceFileSelection = {
  rootId: string;
  path: string;
  sha256: string;
  checked: boolean;
  collapsed: boolean;
  hunks: boolean[];
};

export type ReplaceSelection = {
  files: ReplaceFileSelection[];
};

/** All files and hunks checked by default; groups start expanded. */
export function initReplaceSelection(
  files: readonly SearchReplaceFilePreview[],
): ReplaceSelection {
  return {
    files: files.map((f) => ({
      rootId: f.root_id,
      path: f.path,
      sha256: f.sha256,
      checked: true,
      collapsed: false,
      hunks: f.hunks.map(() => true),
    })),
  };
}

/** Stable key for search scope parameters excluding replacement text. */
export function replaceSearchScopeKey(
  request: SearchReplacePreviewRequest,
): string {
  const { replacement: _ignored, ...scope } = request;
  return JSON.stringify(scope);
}

type HunkLike = {
  line: number;
  end_line?: number;
  before: string;
  after: string;
};

function sameSourceHunks(
  previous: readonly HunkLike[],
  next: readonly HunkLike[],
): boolean {
  if (previous.length !== next.length) return false;
  for (let i = 0; i < previous.length; i++) {
    const a = previous[i]!;
    const b = next[i]!;
    if (
      a.before !== b.before ||
      a.line !== b.line ||
      (a.end_line ?? a.line) !== (b.end_line ?? b.line)
    ) {
      return false;
    }
  }
  return true;
}

/** Reconciles selections across preview refreshes while preserving deliberate exclusions. */
export function reconcileReplaceSelection(
  previous: ReplaceSelection | null,
  previousFiles: readonly SearchReplaceFilePreview[],
  files: readonly SearchReplaceFilePreview[],
  options?: { scopeChanged?: boolean },
): ReplaceSelection {
  if (!previous || options?.scopeChanged) return initReplaceSelection(files);
  const fileKey = (rootId: string, path: string) =>
    JSON.stringify([rootId, path]);
  // Occurrence ordinals distinguish identical hunk bodies.
  const hunkKeys = (hunks: readonly { before: string; after: string }[]) => {
    const counts = new Map<string, number>();
    return hunks.map((h) => {
      const body = JSON.stringify([h.before, h.after]);
      const ordinal = counts.get(body) ?? 0;
      counts.set(body, ordinal + 1);
      return `${body}#${ordinal}`;
    });
  };
  const priorByFile = new Map<
    string,
    {
      selection: ReplaceFileSelection;
      preview: SearchReplaceFilePreview;
      hunkChecked: Map<string, boolean>;
      beforeCounts: Map<string, number>;
      uniqueBeforeChecked: Map<string, boolean>;
    }
  >();
  previous.files.forEach((selection, index) => {
    const preview = previousFiles[index];
    if (!preview) return;
    const hunkChecked = new Map<string, boolean>();
    const beforeCounts = new Map<string, number>();
    preview.hunks.forEach((h) => {
      beforeCounts.set(h.before, (beforeCounts.get(h.before) ?? 0) + 1);
    });
    const uniqueBeforeChecked = new Map<string, boolean>();
    hunkKeys(preview.hunks).forEach((key, hi) => {
      const checked = selection.hunks[hi] ?? true;
      hunkChecked.set(key, checked);
      const before = preview.hunks[hi]!.before;
      if (beforeCounts.get(before) === 1) {
        uniqueBeforeChecked.set(before, checked);
      }
    });
    priorByFile.set(fileKey(selection.rootId, selection.path), {
      selection,
      preview,
      hunkChecked,
      beforeCounts,
      uniqueBeforeChecked,
    });
  });
  return {
    files: files.map((f) => {
      const prior = priorByFile.get(fileKey(f.root_id, f.path));
      if (!prior) {
        return {
          rootId: f.root_id,
          path: f.path,
          sha256: f.sha256,
          checked: f.hunks.length > 0,
          collapsed: false,
          hunks: f.hunks.map(() => true),
        };
      }
      // Unchanged source with identical match sequence (e.g. replacement-only edit):
      // carry over deliberate file and hunk exclusions even while collapsed.
      if (
        prior.selection.sha256 === f.sha256 &&
        sameSourceHunks(prior.preview.hunks, f.hunks)
      ) {
        const hunks = f.hunks.map((_, hi) => prior.selection.hunks[hi] ?? true);
        return {
          rootId: f.root_id,
          path: f.path,
          sha256: f.sha256,
          checked: hunks.some(Boolean),
          collapsed: prior.selection.collapsed,
          hunks,
        };
      }
      const nextBeforeCounts = new Map<string, number>();
      f.hunks.forEach((h) => {
        nextBeforeCounts.set(h.before, (nextBeforeCounts.get(h.before) ?? 0) + 1);
      });
      const exactKeys = hunkKeys(f.hunks);
      const sourceChanged = prior.selection.sha256 !== f.sha256;
      const hasPriorExclusions =
        !prior.selection.checked || prior.selection.hunks.some((on) => !on);
      let ambiguous = false;
      const hunks = f.hunks.map((h, hi) => {
        if (
          prior.beforeCounts.get(h.before) === 1 &&
          nextBeforeCounts.get(h.before) === 1
        ) {
          return prior.uniqueBeforeChecked.get(h.before) ?? true;
        }
        if (sourceChanged) {
          if (hasPriorExclusions) {
            ambiguous = true;
            return false;
          }
          return true;
        }
        return prior.hunkChecked.get(exactKeys[hi]!) ?? true;
      });
      return {
        rootId: f.root_id,
        path: f.path,
        sha256: f.sha256,
        checked: hunks.some(Boolean),
        collapsed: ambiguous ? false : prior.selection.collapsed,
        hunks,
      };
    }),
  };
}

export function toggleReplaceFile(
  selection: ReplaceSelection,
  index: number,
  checked: boolean,
): ReplaceSelection {
  return {
    files: selection.files.map((f, i) => {
      if (i !== index) return f;
      return {
        ...f,
        checked,
        hunks: f.hunks.map(() => checked),
      };
    }),
  };
}

export function toggleReplaceHunk(
  selection: ReplaceSelection,
  fileIndex: number,
  hunkIndex: number,
  checked: boolean,
): ReplaceSelection {
  return {
    files: selection.files.map((f, i) => {
      if (i !== fileIndex) return f;
      const hunks = f.hunks.map((h, hi) => (hi === hunkIndex ? checked : h));
      const any = hunks.some(Boolean);
      return { ...f, hunks, checked: any };
    }),
  };
}

export function setReplaceFileCollapsed(
  selection: ReplaceSelection,
  index: number,
  collapsed: boolean,
): ReplaceSelection {
  return {
    files: selection.files.map((f, i) =>
      i === index ? { ...f, collapsed } : f,
    ),
  };
}

export function replaceSelectionCounts(selection: ReplaceSelection): {
  matches: number;
  files: number;
} {
  let matches = 0;
  let files = 0;
  for (const f of selection.files) {
    const n = f.hunks.filter(Boolean).length;
    if (n > 0) {
      files += 1;
      matches += n;
    }
  }
  return { matches, files };
}

export function selectionToApplyFiles(
  selection: ReplaceSelection,
): SearchReplaceApplyFile[] {
  const out: SearchReplaceApplyFile[] = [];
  for (const f of selection.files) {
    const hunks: number[] = [];
    f.hunks.forEach((on, i) => {
      if (on) hunks.push(i);
    });
    if (hunks.length === 0) continue;
    out.push({
      root_id: f.rootId,
      path: f.path,
      sha256: f.sha256,
      hunks,
    });
  }
  return out;
}

/** Count previewed hunks whose syntactic context matches. */
export function countHunksByContext(
  files: readonly SearchReplaceFilePreview[],
  context: "code" | "comment_or_string",
): number {
  let n = 0;
  for (const f of files) {
    for (const h of f.hunks) {
      if (h.context === context) n++;
    }
  }
  return n;
}

/** Check/uncheck every hunk of one syntactic context class across all files. */
export function setHunksCheckedByContext(
  selection: ReplaceSelection,
  files: readonly SearchReplaceFilePreview[],
  context: "code" | "comment_or_string",
  checked: boolean,
): ReplaceSelection {
  return {
    files: selection.files.map((f, fi) => {
      const preview = files[fi];
      if (!preview) return f;
      const hunks = f.hunks.map((on, hi) =>
        preview.hunks[hi]?.context === context ? checked : on,
      );
      return { ...f, hunks, checked: hunks.some(Boolean) };
    }),
  };
}

export function skipReasonLabel(reason: SearchReplaceSkipReason | undefined): string {
  if (reason === undefined) return "Skipped";
  return Object.hasOwn(SKIP_REASON_LABELS, reason) ? SKIP_REASON_LABELS[reason] : "Skipped for an unknown reason";
}
