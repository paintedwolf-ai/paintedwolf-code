export type PreviewBufferSource =
  | { source: "trust_change"; reviewId: string; changeId: string }
  | { source: "git_preview"; changeId: string; beforeCommit: string; afterCommit: string };

export type FileBufferSource =
  | { source?: undefined; jobId?: never }
  | { source: "worker_job"; jobId?: string }
  | (PreviewBufferSource & { jobId?: never });

export function isSnapshotBuffer(source: FileBufferSource["source"]): boolean {
  return source === "trust_change" || source === "git_preview";
}

export function previewBufferKey(rootId: string, path: string, source: PreviewBufferSource): string {
  switch (source.source) {
    case "trust_change":
      return JSON.stringify([source.source, rootId, path, source.reviewId, source.changeId]);
    case "git_preview":
      return JSON.stringify([source.source, rootId, path, source.changeId, source.beforeCommit, source.afterCommit]);
  }
}
