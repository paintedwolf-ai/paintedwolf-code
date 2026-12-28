import type { LocalDataBucketId } from "../../api/types.ts";
import { formatBytes } from "../../format/format-bytes.ts";

/** Advanced → Cache copy; it never names the engine. */
export const CACHE_SETTINGS_COPY = {
  intro:
    "Clear rebuildable caches and scratch on this device. Chats, API keys, projects, and project overlays are not removed.",
  loadError: "Could not load cache status.",
  clearError: "Could not clear cache.",
  clearing: "Clearing…",
  cleared: "Cleared",
  clearAction: "Clear",
  clearAll: "Clear all",
  clearAllLabel: "Clear all rebuildable data",
  clearAllHint: "Removes every cache and scratch bucket listed above.",
  clearAllConfirmTitle: "Clear all rebuildable data",
  clearMixedConfirmTitle: "Clear local cache and scratch",
  clearBucketTitle: "Clear cache",
  cancel: "Cancel",
  empty: "Empty",
  present: "Present",
  connectHint: "Connect to the backend to manage cache.",
  unknownBucketLabel: "Cache",
  durableKeepNote: "Chats, keys, and projects are kept.",
} as const;

type BucketRecovery = "rebuildable" | "non_recoverable";

type BucketCopy = {
  label: string;
  hint: string;
  clearLabel: string;
  recovery: BucketRecovery;
};

const KNOWN_BUCKET_COPY: Record<LocalDataBucketId, BucketCopy> = {
  web_index: {
    label: "Web research index",
    hint: "Cached pages and warming history for web research.",
    clearLabel: "Clear web research index",
    recovery: "rebuildable",
  },
  source_observations: {
    label: "Project file observations",
    hint: "Rebuildable file timestamps and digests used to accelerate project refresh.",
    clearLabel: "Clear project file observations",
    recovery: "rebuildable",
  },
  source_catalog: {
    label: "Project file index",
    hint: "Rebuildable file tree, search, and file picker data. Open views keep the data they need until closed. Repository files are kept.",
    clearLabel: "Clear project file index",
    recovery: "rebuildable",
  },
  fetch_cache: {
    label: "Fetched pages",
    hint: "Bodies saved from opening web pages.",
    clearLabel: "Clear fetched pages",
    recovery: "rebuildable",
  },
  osv_cache: {
    label: "Vulnerability database",
    hint: "Shared scanner database download.",
    clearLabel: "Clear vulnerability database",
    recovery: "rebuildable",
  },
  modelfeed: {
    label: "Model catalog",
    hint: "Last-good models.dev catalog snapshot.",
    clearLabel: "Clear model catalog",
    recovery: "rebuildable",
  },
  pricing_cache: {
    label: "Pricing rates",
    hint: "Downloaded pricing tables used for spend estimates.",
    clearLabel: "Clear pricing rates",
    recovery: "rebuildable",
  },
  browser_cache: {
    label: "Managed browser",
    hint: "Browser binary and ephemeral browse profiles.",
    clearLabel: "Clear managed browser",
    recovery: "rebuildable",
  },
  extension_cache: {
    label: "Extension packages",
    hint: "Downloaded extension and suite package bodies. Desired installs and locks are kept.",
    clearLabel: "Clear extension packages",
    recovery: "rebuildable",
  },
  debug_logs: {
    label: "Debug logs",
    hint: "Diagnostic JSONL captures. Does not turn off full debug logging.",
    clearLabel: "Clear debug logs",
    recovery: "non_recoverable",
  },
  scan_scratch: {
    label: "Scanner scratch",
    hint: "Temporary scan output and cached verify-command detection.",
    clearLabel: "Clear scanner scratch",
    recovery: "rebuildable",
  },
  worker_branches: {
    label: "Worker branches",
    hint: "Working copies kept for completed worker changes awaiting review. Cleared copies are rebuilt when needed; running work is kept.",
    clearLabel: "Clear worker branches",
    recovery: "rebuildable",
  },
  session_scratch: {
    label: "Session scratch",
    hint: "Working files agents keep for each chat, removed when the chat is deleted. Clearing keeps running chats' files; cleared files can't be restored.",
    clearLabel: "Clear session scratch",
    recovery: "non_recoverable",
  },
};

/** Label/hint/recovery for a host bucket id. Unknown ids get a generic non-recoverable classification (no path). */
export function cacheBucketCopy(id: string): BucketCopy {
  const known = KNOWN_BUCKET_COPY[id as LocalDataBucketId];
  if (known) return known;
  return {
    label: CACHE_SETTINGS_COPY.unknownBucketLabel,
    hint: id,
    clearLabel: `Clear ${id}`,
    recovery: "non_recoverable",
  };
}

export function cacheClearConfirmTitle(bucketIds: readonly string[]): string {
  if (bucketIds.length <= 1) {
    return CACHE_SETTINGS_COPY.clearBucketTitle;
  }
  const allRebuildable = bucketIds.every(
    (id) => cacheBucketCopy(id).recovery === "rebuildable",
  );
  return allRebuildable
    ? CACHE_SETTINGS_COPY.clearAllConfirmTitle
    : CACHE_SETTINGS_COPY.clearMixedConfirmTitle;
}

export function cacheClearBucketConfirm(id: string): string {
  const { label, recovery } = cacheBucketCopy(id);
  if (recovery === "rebuildable") {
    return `Clear “${label}”? ${CACHE_SETTINGS_COPY.durableKeepNote} It can be rebuilt later.`;
  }
  if (id === "session_scratch") {
    return `Clear “${label}”? ${CACHE_SETTINGS_COPY.durableKeepNote} Running chats' files are kept; cleared files can't be restored.`;
  }
  return `Clear “${label}”? ${CACHE_SETTINGS_COPY.durableKeepNote} Cleared files can't be restored.`;
}

export function cacheClearAllConfirm(bucketIds: readonly string[]): string {
  const labels = bucketIds.map((id) => cacheBucketCopy(id).label);
  const list =
    labels.length === 0
      ? "all listed buckets"
      : labels.map((l) => `• ${l}`).join("\n");
  const allRebuildable =
    bucketIds.length > 0 &&
    bucketIds.every((id) => cacheBucketCopy(id).recovery === "rebuildable");
  if (allRebuildable) {
    return `Clear all rebuildable cache and scratch?\n\n${list}\n\n${CACHE_SETTINGS_COPY.durableKeepNote}`;
  }
  const includesSessionScratch = bucketIds.includes("session_scratch");
  const recoveryNote = includesSessionScratch
    ? "Running chats' files are kept; cleared session scratch and non-rebuildable files can't be restored."
    : "Cleared non-rebuildable files can't be restored.";
  return `Clear selected local cache and scratch?\n\n${list}\n\n${CACHE_SETTINGS_COPY.durableKeepNote} ${recoveryNote}`;
}

export function cachePresenceLabel(
  present: boolean,
  bytes: number | undefined,
): string {
  if (!present) return CACHE_SETTINGS_COPY.empty;
  const size = formatBytes(bytes);
  return size || CACHE_SETTINGS_COPY.present;
}
