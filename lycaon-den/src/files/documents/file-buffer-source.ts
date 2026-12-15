type PreviewBufferSource =
  | { source: "trust_change"; reviewId: string; changeId: string }
  | { source: "git_preview"; changeId: string; beforeCommit: string; afterCommit: string };

export type FileBufferSource =
  | { source?: undefined; jobId?: never }
  | { source: "worker_job"; jobId?: string }
  | (PreviewBufferSource & { jobId?: never });
