import { LycaonApiError } from "../../api/http.ts";
import {
  applyFilesBufferLoadError,
  applyFilesBufferUnsupportedEncoding,
  applyFilesBufferWorkerFault,
} from "../documents/project-files-buffer-io.ts";
import type { FileBufferKey } from "./project-files-model.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";

/** Map a GET /source failure onto buffer state (info card vs load error vs worker fault). */
export function applyProjectSourceLoadFailure(
  projectId: string,
  key: FileBufferKey,
  err: unknown,
): void {
  if (err instanceof LycaonApiError) {
    if (err.code === API_ERROR_CODE.UNSUPPORTED_ENCODING) {
      const raw = err.details?.detected;
      const detected =
        typeof raw === "string" && raw.trim() ? raw.trim() : "unknown";
      applyFilesBufferUnsupportedEncoding(projectId, key, detected);
      return;
    }
    if (err.code === API_ERROR_CODE.WORKER_WORKSPACE_REPLACED) {
      applyFilesBufferWorkerFault(projectId, key, "replaced", "This worker workspace is out of date.");
      return;
    }
    if (err.code === API_ERROR_CODE.WORKER_WORKSPACE_CLEARED) {
      applyFilesBufferWorkerFault(projectId, key, "cleared", "Cleared to save space.");
      return;
    }
    if (err.code === API_ERROR_CODE.WORKER_WORKSPACE_GONE) {
      applyFilesBufferWorkerFault(projectId, key, "gone", "This worker workspace is no longer available.");
      return;
    }
    if (err.code === API_ERROR_CODE.WORKER_WORKSPACE_VOLUME_UNAVAILABLE) {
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
