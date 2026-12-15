import type { SourceOperationStatus } from "../api/types.ts";
import { SOURCE_OPERATION_STATE } from "../api/vocab.generated.ts";
import { binarySize } from "../format/format-bytes.ts";

const phases: Record<string, string> = {
  preparing: "Checking files…",
  checking: "Checking file contents…",
  preserving: "Preserving undo data…",
  copying: "Copying…",
  restoring: "Restoring…",
  verifying: "Verifying files…",
  applying: "Applying changes…",
  recording: "Recording file history…",
};

const labels: Record<string, string> = {
  createProjectSourceEntry: "Create",
  renameProjectSource: "Move",
  copyProjectSource: "Copy",
  deleteProjectSource: "Move to trash",
  undoProjectSourceHistory: "Undo",
  redoProjectSourceHistory: "Redo",
};

export function fileOperationLabel(state: SourceOperationStatus): string {
  return Object.hasOwn(labels, state.operation) ? labels[state.operation]! : "File operation";
}

export function fileOperationDetail(state: SourceOperationStatus): string {
  switch (state.state) {
    case SOURCE_OPERATION_STATE.QUEUED: return "Waiting to start…";
    case SOURCE_OPERATION_STATE.COMPLETED: return "Completed";
    case SOURCE_OPERATION_STATE.CANCELED: return "Canceled";
    case SOURCE_OPERATION_STATE.INTERRUPTED: return "Interrupted. Retry when ready.";
    case SOURCE_OPERATION_STATE.FAILED: {
      if (state.error?.message) return state.error.message;
      return "Could not complete this operation.";
    }
    case SOURCE_OPERATION_STATE.RUNNING:
      break;
    default:
      state.state satisfies never;
      return "Unknown file operation status";
  }
  const phase = Object.hasOwn(phases, state.phase) ? phases[state.phase]! : "Working…";
  const progress: string[] = [];
  if (state.entries_processed > 0) progress.push(`${state.entries_processed.toLocaleString()} entries`);
  if (state.bytes_processed > 0) {
    const { value, unit } = binarySize(state.bytes_processed);
    progress.push(`${value.toLocaleString(undefined, { maximumFractionDigits: 1 })} ${unit}`);
  }
  return progress.length ? `${phase} ${progress.join(" · ")} processed` : phase;
}

export function fileOperationRetryable(state: SourceOperationStatus): boolean {
  if (state.state === SOURCE_OPERATION_STATE.INTERRUPTED || state.state === SOURCE_OPERATION_STATE.CANCELED) return true;
  if (state.state !== SOURCE_OPERATION_STATE.FAILED) return false;
  return state.error?.retryable === true;
}
