import type { SourceOperationStatus } from "../api/types.ts";
import { SOURCE_OPERATION_STATE } from "../api/vocab.generated.ts";
import { FILE_OPERATION_PHASE_LABELS } from "./file-operation-phase.generated.ts";

const labels = {
  createProjectSourceEntry: "Create",
  renameProjectSource: "Move",
  copyProjectSource: "Copy",
  deleteProjectSource: "Move to trash",
  undoProjectSourceHistory: "Undo",
  redoProjectSourceHistory: "Redo",
} as const satisfies Record<SourceOperationStatus["operation"], string>;

export function fileOperationLabel(state: SourceOperationStatus): string {
  return Object.hasOwn(labels, state.operation) ? labels[state.operation] : "Unknown file operation";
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
    case SOURCE_OPERATION_STATE.RUNNING: {
      const phase = Object.hasOwn(FILE_OPERATION_PHASE_LABELS, state.phase)
        ? FILE_OPERATION_PHASE_LABELS[state.phase]
        : "Working on an unknown step…";
      const progress: string[] = [];
      if (state.entries_processed > 0) progress.push(`${state.entries_processed.toLocaleString()} entries`);
      if (state.bytes_processed > 0) {
        const units = ["B", "KiB", "MiB", "GiB", "TiB"];
        const index = Math.min(units.length - 1, Math.floor(Math.log(state.bytes_processed) / Math.log(1024)));
        progress.push(`${(state.bytes_processed / 1024 ** index).toLocaleString(undefined, { maximumFractionDigits: 1 })} ${units[index]}`);
      }
      return progress.length ? `${phase} ${progress.join(" · ")} processed` : phase;
    }
    default:
      state.state satisfies never;
      return "Unknown file operation status";
  }
}

export function fileOperationRetryable(state: SourceOperationStatus): boolean {
  if (state.state === SOURCE_OPERATION_STATE.INTERRUPTED || state.state === SOURCE_OPERATION_STATE.CANCELED) return true;
  if (state.state !== SOURCE_OPERATION_STATE.FAILED) return false;
  return state.error?.retryable === true;
}
