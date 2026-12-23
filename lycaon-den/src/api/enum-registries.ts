/**
 * Wire-enum registries for Den invariant tests, parsed from generated `types.ts`.
 * Subset filters (e.g. resolved checkpoints) are predicates over the full registry.
 */
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import type {
  AttachmentKind,
  BriefingTextForm,
  CheckpointStatus,
  CommandActivityPhase,
  MessageKind,
  ApprovalGrantCategory,
  PackageIdentityStatus,
  WorkerMessageBlockReason,
  WorkerMessageReadState,
  WorkerMessageSenderRole,
  WorkerReplyState,
  WorkerResultDisposition,
  WorkerRoundNextRefused,
  WorkerState,
  WorkerStateReason,
  WorkerStatus,
  WorkerSummaryStatus,
  WorkflowBoundaryKind,
  WorkflowRunStatus,
} from "./types.ts";
import { parseTSEnumUnions } from "./openapi-sync.ts";

const typesPath = join(dirname(fileURLToPath(import.meta.url)), "types.ts");

let cachedEnums: Map<string, string[]> | undefined;

function loadWireEnums(): Map<string, string[]> {
  if (!cachedEnums) {
    cachedEnums = parseTSEnumUnions(readFileSync(typesPath, "utf8"));
  }
  return cachedEnums;
}

export function wireEnumValues<T extends string>(
  schemaName: (typeof WIRE_ENUM_REGISTRY_NAMES)[number],
): readonly T[] {
  const values = loadWireEnums().get(schemaName);
  if (!values?.length) {
    throw new Error(
      `wire enum ${schemaName} missing from generated types.ts — run ./task codegen:den-types`,
    );
  }
  return values as T[];
}

/** Every CheckpointStatus on the wire. */
export function allCheckpointStatuses(): readonly CheckpointStatus[] {
  return wireEnumValues<CheckpointStatus>("CheckpointStatus");
}

/** Every MessageKind on the wire. */
export function allMessageKinds(): readonly MessageKind[] {
  return wireEnumValues<MessageKind>("MessageKind");
}

/** Durable decision chicklets — pending is live UI, not action-completeness. */
export function resolvedCheckpointStatuses(): readonly Exclude<
  CheckpointStatus,
  "pending"
>[] {
  return allCheckpointStatuses().filter(
    (status): status is Exclude<CheckpointStatus, "pending"> =>
      status !== "pending",
  );
}

/** Every WorkerStatus on the wire (roster job lifecycle). */
export function allWorkerStatuses(): readonly WorkerStatus[] {
  return wireEnumValues<WorkerStatus>("WorkerStatus");
}

/** Every WorkerState on the wire. */
export function allWorkerStates(): readonly WorkerState[] {
  return wireEnumValues<WorkerState>("WorkerState");
}

/** Every WorkerStateReason on the wire. */
export function allWorkerStateReasons(): readonly WorkerStateReason[] {
  return wireEnumValues<WorkerStateReason>("WorkerStateReason");
}

/** Every WorkerResultDisposition on the wire. */
export function allWorkerResultDispositions(): readonly WorkerResultDisposition[] {
  return wireEnumValues<WorkerResultDisposition>("WorkerResultDisposition");
}

/** Every WorkerMessageReadState on the wire. */
export function allWorkerMessageReadStates(): readonly WorkerMessageReadState[] {
  return wireEnumValues<WorkerMessageReadState>("WorkerMessageReadState");
}

/** Every WorkerMessageBlockReason on the wire. */
export function allWorkerMessageBlockReasons(): readonly WorkerMessageBlockReason[] {
  return wireEnumValues<WorkerMessageBlockReason>("WorkerMessageBlockReason");
}

/** Every WorkerReplyState on the wire. */
export function allWorkerReplyStates(): readonly WorkerReplyState[] {
  return wireEnumValues<WorkerReplyState>("WorkerReplyState");
}

/** Every WorkerRoundNextRefused on the wire. */
export function allWorkerRoundNextRefusals(): readonly WorkerRoundNextRefused[] {
  return wireEnumValues<WorkerRoundNextRefused>("WorkerRoundNextRefused");
}

/** Every WorkerMessageSenderRole on the wire. */
export function allWorkerMessageSenderRoles(): readonly WorkerMessageSenderRole[] {
  return wireEnumValues<WorkerMessageSenderRole>("WorkerMessageSenderRole");
}

/** Every WorkerSummaryStatus on the wire (canonical task-row patch). */
export function allWorkerSummaryStatuses(): readonly WorkerSummaryStatus[] {
  return wireEnumValues<WorkerSummaryStatus>("WorkerSummaryStatus");
}

/** Every WorkflowRunStatus on the wire. */
export function allWorkflowRunStatuses(): readonly WorkflowRunStatus[] {
  return wireEnumValues<WorkflowRunStatus>("WorkflowRunStatus");
}

/** Every WorkflowBoundaryKind on the wire. */
export function allWorkflowBoundaryKinds(): readonly WorkflowBoundaryKind[] {
  return wireEnumValues<WorkflowBoundaryKind>("WorkflowBoundaryKind");
}

/** Every reusable lease category on the wire. */
export function allApprovalGrantCategories(): readonly ApprovalGrantCategory[] {
  return wireEnumValues<ApprovalGrantCategory>("ApprovalGrantCategory");
}

/** Every PackageIdentityStatus on the wire. */
export function allPackageIdentityStatuses(): readonly PackageIdentityStatus[] {
  return wireEnumValues<PackageIdentityStatus>("PackageIdentityStatus");
}

/** Every AttachmentKind on the wire. */
export function allAttachmentKinds(): readonly AttachmentKind[] {
  return wireEnumValues<AttachmentKind>("AttachmentKind");
}

/** Every BriefingTextForm on the wire. */
export function allBriefingTextForms(): readonly BriefingTextForm[] {
  return wireEnumValues<BriefingTextForm>("BriefingTextForm");
}

/** Every CommandActivityPhase on the wire. */
export function allCommandActivityPhases(): readonly CommandActivityPhase[] {
  return wireEnumValues<CommandActivityPhase>("CommandActivityPhase");
}

/** Schema names defined by this registry surface (self-updating coverage guard). */
export const WIRE_ENUM_REGISTRY_NAMES = [
  "CheckpointStatus",
  "MessageKind",
  "ApprovalGrantCategory",
  "WorkerStatus",
  "WorkerState",
  "WorkerStateReason",
  "WorkerResultDisposition",
  "WorkerMessageReadState",
  "WorkerMessageBlockReason",
  "WorkerReplyState",
  "WorkerRoundNextRefused",
  "WorkerMessageSenderRole",
  "WorkerSummaryStatus",
  "WorkflowRunStatus",
  "WorkflowBoundaryKind",
  "PackageIdentityStatus",
  "AttachmentKind",
  "BriefingTextForm",
  "CommandActivityPhase",
] as const;
