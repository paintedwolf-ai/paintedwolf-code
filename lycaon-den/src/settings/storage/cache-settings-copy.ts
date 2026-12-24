import type { LocalDataBucketId, LocalDataBucketStatus } from "../../api/types.ts";
import { formatBytes } from "../../format/format-bytes.ts";

/** Advanced → Cache copy; it never names the engine. */
export const CACHE_SETTINGS_COPY = {
  intro:
    "Clear caches and saved work on this device. Chats, API keys, projects, and project overlays are not removed.",
  loadError: "Could not load cache status.",
  clearError: "Could not clear cache.",
  clearing: "Clearing…",
  cleared: "Cleared",
  clearAction: "Clear",
  clearAll: "Clear all",
  clearAllLabel: "Clear all caches and saved work",
  clearAllHint: "Clears everything listed above.",
  cancel: "Cancel",
  empty: "Empty",
  present: "Present",
  connectHint: "Connect to the backend to manage cache.",
  unknownBucketLabel: "Other data",
  durableKeepNote: "Chats, keys, and projects are kept.",
} as const;

type BucketCopy = { label: string; hint: string; clearLabel: string };

const KNOWN_BUCKET_COPY: Record<LocalDataBucketId, BucketCopy> = {
  web_index: {
    label: "Web research index",
    hint: "Cached pages and warming history for web research.",
    clearLabel: "Clear web research index",
  },
  source_observations: {
    label: "Project file observations",
    hint: "File timestamps and digests used to accelerate project refresh.",
    clearLabel: "Clear project file observations",
  },
  source_catalog: {
    label: "Project file index",
    hint: "File tree, search, and file picker data. Open views keep the data they need until closed. Repository files are kept.",
    clearLabel: "Clear project file index",
  },
  fetch_cache: {
    label: "Fetched pages",
    hint: "Bodies saved from opening web pages.",
    clearLabel: "Clear fetched pages",
  },
  osv_cache: {
    label: "Vulnerability database",
    hint: "Shared scanner database download.",
    clearLabel: "Clear vulnerability database",
  },
  modelfeed: {
    label: "Model catalog",
    hint: "Last-good models.dev catalog snapshot.",
    clearLabel: "Clear model catalog",
  },
  pricing_cache: {
    label: "Pricing rates",
    hint: "Downloaded pricing tables used for spend estimates.",
    clearLabel: "Clear pricing rates",
  },
  browser_cache: {
    label: "Managed browser",
    hint: "Browser binary and ephemeral browse profiles.",
    clearLabel: "Clear managed browser",
  },
  extension_cache: {
    label: "Extension packages",
    hint: "Downloaded extension and suite package bodies. Desired installs and locks are kept.",
    clearLabel: "Clear extension packages",
  },
  debug_logs: {
    label: "Debug logs",
    hint: "Diagnostic JSONL captures. Does not turn off full debug logging.",
    clearLabel: "Clear debug logs",
  },
  scan_scratch: {
    label: "Scanner scratch",
    hint: "Temporary scan output and cached verify-command detection.",
    clearLabel: "Clear scanner scratch",
  },
  worker_branches: {
    label: "Worker branches",
    hint: "Working copies kept for completed worker changes awaiting review. Running work is kept.",
    clearLabel: "Clear worker branches",
  },
  session_scratch: {
    label: "Chat work files",
    hint: "Scratch files and command output copies. Running chats are kept.",
    clearLabel: "Clear chat work files",
  },
  investigations: {
    label: "Saved SQL investigations",
    hint: "Tables and views saved in chats. Running chats are kept.",
    clearLabel: "Clear saved SQL investigations",
  },
};

export function isCacheBucket(id: string): id is LocalDataBucketId {
  return Object.hasOwn(KNOWN_BUCKET_COPY, id);
}

/** Label/hint for a host bucket id. Unknown ids get a generic label (no path). */
export function cacheBucketCopy(id: string): BucketCopy {
  if (isCacheBucket(id)) return KNOWN_BUCKET_COPY[id];
  return {
    label: CACHE_SETTINGS_COPY.unknownBucketLabel,
    hint: id,
    clearLabel: `Clear ${id}`,
  };
}

type ClearTarget = Pick<LocalDataBucketStatus, "id" | "rebuildable">;

export function cacheClearBucketConfirm(bucket: ClearTarget): string {
  const after = bucket.rebuildable ? "This can be rebuilt later." : "This can’t be rebuilt.";
  return `Clear “${cacheBucketCopy(bucket.id).label}”? ${CACHE_SETTINGS_COPY.durableKeepNote} ${after}`;
}

export function cacheClearAllConfirm(buckets: readonly ClearTarget[]): string {
  const section = (heading: string, rebuildable: boolean) => {
    const labels = buckets.filter((b) => b.rebuildable === rebuildable).map((b) => `• ${cacheBucketCopy(b.id).label}`);
    return labels.length > 0 ? [heading, ...labels].join("\n") : "";
  };
  return [
    `${CACHE_SETTINGS_COPY.clearAllLabel}?`,
    section("Can be rebuilt later:", true),
    section("Can’t be rebuilt:", false),
    CACHE_SETTINGS_COPY.durableKeepNote,
  ].filter(Boolean).join("\n\n");
}

export function cachePresenceLabel(
  present: boolean,
  bytes: number | undefined,
): string {
  if (!present) return CACHE_SETTINGS_COPY.empty;
  const size = formatBytes(bytes);
  return size || CACHE_SETTINGS_COPY.present;
}
