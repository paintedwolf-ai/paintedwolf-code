/** Merge state for a dirty buffer and its disk version. */
import type { SourceEncoding } from "../../api/types.ts";
import type { CheckoutDestination } from "./checkout-draft-save.ts";

/** A checkout whose version was read for the merge. */
export type ReviewedDestination = CheckoutDestination & { encoding: SourceEncoding };

export type BufferMergeModel = {
  /** Buffer that originated the merge. */
  bufferKey: string;
  documentRevision: number;
  comparison?: "disk" | "retained";
  mine: string;
  theirs: string;
  theirsSha256: string;
  /** Where theirs is, and the merge goes, when not at the buffer's own address. */
  destination?: ReviewedDestination;
};

export type BufferMergeApplyPayload = {
  bufferKey: string;
  documentRevision: number;
  content: string;
  baseSha256: string;
  destination?: ReviewedDestination;
};

/** Build the accepted merge payload. */
export function mergeApplyPayload(
  model: BufferMergeModel,
  mergedMine: string,
): BufferMergeApplyPayload {
  return {
    bufferKey: model.bufferKey,
    documentRevision: model.documentRevision,
    content: mergedMine,
    baseSha256: model.theirsSha256,
    destination: model.destination,
  };
}
