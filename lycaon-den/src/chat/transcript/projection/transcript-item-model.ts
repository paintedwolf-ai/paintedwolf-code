import type { ChatContentReference, Message, MessageContentPart, CheckpointDecisionMeta, IndexWarmingMeta, CitationGrounding, NavigationReference, BlueprintMeta, ProgressChange, ProgressStep, TurnLoad } from "../../../api/types.ts";
import type { PendingSend } from "../../send/pending-sends.ts";
import type { FileEditFold } from "../../file-edit/file-edit-fold.ts";
import { type ToolPartView } from "../../tool/tool-part-model.ts";
import type { TurnLoadRow } from "../../turnload/turn-load-rows.ts";

export type ActivitySpanEntry =
  | { kind: "tool"; part: ToolPartView; batchOrder?: number }
  | {
      kind: "index_warming";
      key: string;
      meta: IndexWarmingMeta;
      workflowRunId?: string;
    }
  | {
      /** A decision the engine made for the span's turn, drawn like the call it replaced. */
      kind: "turn_load";
      key: string;
      row: TurnLoadRow;
    };

export function activitySpanEntryKey(entry: ActivitySpanEntry): string {
  return entry.kind === "tool" ? entry.part.id : entry.key;
}

/** A check-in's typed facts. Arguments compacted behind a reference are read from it when drawn. */
export type CheckInNote = {
  needsReply: boolean;
  retainedArgs?: { reference: ChatContentReference; messageId: string; textKey: string };
};

export type ActivityGroupSection = "activities" | "approvals" | "files";

export type ActivityGroupApproval = {
  kind: "checkpoint";
  key: string;
  parentMessageId: string;
  call?: { tool: string; index: number; resultMessageId?: string };
  toolCallId?: string;
  meta: CheckpointDecisionMeta;
};

export type ActivityGroupItem = {
  kind: "activity_group";
  key: string;
  /** Non-empty sections ordered by canonical first-visibility key. */
  sectionOrder: ActivityGroupSection[];
  approvals: ActivityGroupApproval[];
  folds: FileEditFold[];
  filesOmitted?: number;
  headline: string;
  entries: ActivitySpanEntry[];
  anchorMessageId: string;
};

export type TranscriptItem =
  | {
      kind: "user";
      key: string;
      text: string;
      contentParts?: MessageContentPart[];
      artifactIds?: string[];
      /** Set when the request came from the coordinator rather than a person. */
      from?: "coordinator";
    }
  | {
      /** Local presentation, never a host message or turn boundary. */
      kind: "pending_user";
      key: string;
      text: string;
      pending: PendingSend;
    }
  | {
      kind: "assistant";
      key: string;
      text: string;
      grounding?: CitationGrounding;
      navigationRefs?: NavigationReference[];
      /** A check-in the sender sent while it kept working; it reads as a note. */
      note?: CheckInNote;
    }
  | {
      kind: "draft";
      key: string;
      text: string;
      /** True while the host streams into the slot before commit. */
      live?: boolean;
      /** Live completion-token estimate while streaming (0 once settled). */
      generatingTokens?: number;
      draftVersionCount?: number;
      draftStatus?: import("../../../api/types.ts").DraftStatus;
    }
  | {
      kind: "workflow_feedback";
      key: string;
      meta: import("../../../api/types.ts").WorkflowFeedbackMeta;
      runId?: string;
    }
  | {
      /** The host's note for a phase it holds; its progress is read from the record the note names. */
      kind: "workflow_explain";
      key: string;
      meta: import("../../../api/types.ts").WorkflowExplainMeta;
      runId?: string;
    }
  | {
      kind: "index_warming";
      key: string;
      meta: IndexWarmingMeta;
      workflowRunId?: string;
    }
  | { kind: "progress_complete"; key: string; steps: ProgressStep[] }
  | {
      kind: "progress_update";
      key: string;
      initial: boolean;
      steps: ProgressStep[];
      changes: ProgressChange[];
      summary?: import("../../../api/types.ts").ProgressUpdateSummary;
    }
  | { kind: "tool"; key: string; part: ToolPartView; batchOrder?: number }
  | {
      /** Renders only inside an activity span, beside the calls it decided for. */
      kind: "turn_load";
      key: string;
      row: TurnLoadRow;
    }
  | ActivityGroupItem
  | {
      kind: "worker_file_edit";
      key: string;
      anchorMessageId: string;
      /** Project snapshots from the committed promotion. */
      folds: FileEditFold[];
      ts: string;
    }
  | {
      kind: "blueprint_card";
      key: string;
      meta: BlueprintMeta;
      content: string;
      view: import("../../../blueprint/blueprint-inline-card-model.ts").BlueprintInlineCardView;
    }
  | {
      kind: "checkpoint";
      key: string;
      parentMessageId: string;
      /** The call it decides for, when this transcript holds it; the row follows that call's. */
      call?: { tool: string; index: number; resultMessageId?: string };
      toolCallId?: string;
      /** True when anchored from a delegated worker session rather than coordinator calls. */
      childSession?: boolean;
      meta: CheckpointDecisionMeta;
    }
  | {
      /** Visible row without a specialized card. */
      kind: "fallback";
      key: string;
      role: string;
      messageKind?: string;
      text: string;
    }
  | { kind: "workflow_boundary"; key: string; label: string }
  | {
      /** A host notice for the person; its row carries the catalog code and that code's message. */
      kind: "host_notice";
      key: string;
      code: string;
      text: string;
    }
  | TranscriptTimeItem;

/** Rows inserted by transcript-time-rows.ts. */

export type TranscriptTimeItem =
  | {
      /** Dates the row after it: the first row of a day, or the first after a quiet hour. */
      kind: "time_marker";
      key: string;
      variant: "day" | "gap";
      /** Epoch ms of the dated row. */
      at: number;
      anchorMessageId: string;
    }
  | {
      /** Where rows begin that arrived after the person last had this chat on screen. */
      kind: "unread_marker";
      key: string;
      /** Epoch ms of the seen stamp the marker compares against. */
      seenAt: number;
      anchorMessageId: string;
    }
  | {
      /** When one visible user turn's work finished, and how long it worked. */
      kind: "turn_tail";
      key: string;
      openingMessageId: string;
      /** Last message of the turn; the tail follows its row. */
      anchorMessageId: string;
      /** When the opening prompt was recorded; null when its timestamp is unreadable. */
      startedAt: number | null;
      /** Null reserves the timing row while the turn is still open. */
      settledAt: number | null;
      activeMs: number;
      workMs: number;
    };

export type RawTranscriptItem = Exclude<
  TranscriptItem,
  { kind: "activity_group" | "pending_user" } | TranscriptTimeItem
>;

export type DisplayTranscriptItem = Exclude<
  TranscriptItem,
  { kind: "index_warming" | "turn_load" }
>;

export type TranscriptBuildOptions = {
  sessionId?: string;
  /** Shows benign tool activity when enabled. */
  verboseMode?: boolean;
  /** Decision-engine receipts keyed by the user message that opened their turn. */
  turnLoads?: Readonly<Record<string, readonly TurnLoad[]>>;
  /** Backing messages for ordinal and call resolution during projection. */
  messages?: readonly Message[];
  /** Precomputed transcript order when raw items are already sorted. */
  order?: import("./transcript-item-order.ts").TranscriptOrder;
};

export type TranscriptItemKind = TranscriptItem["kind"];

export type TranscriptItemKindMeta = {
  readonly prose: boolean;
  readonly message: boolean;
  readonly prompt: boolean;
  readonly marker: boolean;
  readonly timeItem: boolean;
  readonly ordinal: boolean;
  readonly refreshable: boolean;
};

const ROW = (overrides: Partial<TranscriptItemKindMeta> = {}): TranscriptItemKindMeta => ({
  prose: false,
  message: false,
  prompt: false,
  marker: false,
  timeItem: false,
  ordinal: true,
  refreshable: false,
  ...overrides,
});

/** Single exhaustive property table for every TranscriptItem kind. */
export const TRANSCRIPT_ITEM_KIND_META = {
  user: ROW({ message: true, prompt: true }),
  pending_user: ROW({ message: true, prompt: true, ordinal: false }),
  assistant: ROW({ prose: true, message: true }),
  draft: ROW({ prose: true }),
  workflow_feedback: ROW({ refreshable: true }),
  workflow_explain: ROW(),
  index_warming: ROW(),
  progress_complete: ROW(),
  progress_update: ROW(),
  tool: ROW({ refreshable: true }),
  turn_load: ROW({ ordinal: false }),
  activity_group: ROW(),
  worker_file_edit: ROW({ ordinal: false }),
  blueprint_card: ROW(),
  checkpoint: ROW({ ordinal: false }),
  fallback: ROW({ message: true }),
  workflow_boundary: ROW(),
  host_notice: ROW(),
  time_marker: ROW({ marker: true, timeItem: true, ordinal: false }),
  unread_marker: ROW({ marker: true, timeItem: true, ordinal: false }),
  turn_tail: ROW({ timeItem: true, ordinal: false }),
} as const satisfies Record<TranscriptItemKind, TranscriptItemKindMeta>;

export function isTranscriptItemKind(kind: string | undefined): kind is TranscriptItemKind {
  return kind !== undefined && Object.hasOwn(TRANSCRIPT_ITEM_KIND_META, kind);
}
