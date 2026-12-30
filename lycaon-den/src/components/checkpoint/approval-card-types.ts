import type { AppNotice } from "../../notices/notice-model.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { PendingCheckpoint } from "../../chat/checkpoint/checkpoint-model.ts";

export type ContentResolveBody = {
  decision: "approve" | "reject" | "approve_partial";
  approvedHunks?: string[];
  /** True when the No button carried the composer draft as guidance. */
  withGuidance?: boolean;
};

export type ContentSkipSelection = {
  decision: "approve" | "approve_partial";
  approvedHunks?: string[];
};

export type ApprovalResolveOptions = {
  optionId?: string;
  /** Chosen rung per entry in plan.path_subjects (0 = requested path). */
  pathRungs?: number[];
  /** True when the No button carried the composer draft as guidance. */
  withGuidance?: boolean;
};

export type ApprovalCardProps = {
  client?: LycaonClient;
  checkpoint: PendingCheckpoint;
  sessionId?: string;
  projectId?: string;
  resolving?: boolean;
  decisionNotice?: AppNotice;
  /** The checkpoint has resolved; the card stays only for the dock's exit. */
  inert?: boolean;
  onToolApproval: (
    action: "approve" | "reject",
    options?: ApprovalResolveOptions,
  ) => void;
  onContentApply: (body: ContentResolveBody) => void;
  onSkipReviewPath?: (mode: "day" | "always", selection?: ContentSkipSelection) => void;
  onShowInChat?: (toolCallId: string) => void;
  /** Controlled minimize state; omit to keep it card-local. */
  minimized?: boolean;
  onMinimizedChange?: (next: boolean) => void;
};
