import { LycaonApiError } from "../../api/http.ts";
import {
  applyFilesBufferLoadError,
  applyFilesBufferUnsupportedEncoding,
  applyFilesBufferWorkerFault,
} from "../documents/project-files-buffer-io.ts";
import type { FileBufferKey } from "./project-files-model.ts";

/** Map a GET /source failure onto buffer state (info card vs load error vs worker fault). */
export function applyProjectSourceLoadFailure(
  projectId: string,
  key: FileBufferKey,
  err: unknown,
): void {
  if (err instanceof LycaonApiError) {
    if (err.code === "unsupported_encoding") {
      const raw = err.details?.detected;
      const detected =
        typeof raw === "string" && raw.trim() ? raw.trim() : "unknown";
      applyFilesBufferUnsupportedEncoding(projectId, key, detected);
      return;
    }
    if (err.code === "worker_workspace_replaced") {
      applyFilesBufferWorkerFault(projectId, key, "replaced", "This worker workspace is out of date.");
      return;
    }
    if (err.code === "worker_workspace_cleared") {
      applyFilesBufferWorkerFault(projectId, key, "cleared", "Cleared to save space.");
      return;
    }
    if (err.code === "worker_workspace_gone") {
      applyFilesBufferWorkerFault(projectId, key, "gone", "This worker workspace is no longer available.");
      return;
    }
    if (err.code === "worker_workspace_volume_unavailable") {
      applyFilesBufferWorkerFault(projectId, key, "volume_unavailable", "Drive not connected.");
      return;
    }
  }
  applyFilesBufferLoadError(
    projectId,
    key,
    err instanceof Error ? err.message : "Failed to load file",
  );
}
