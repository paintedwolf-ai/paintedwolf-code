import { LycaonApiError } from "../../api/http.ts";

/**
 * Source of the refusal for a worker path that carries no workspace key; every
 * worker read, listing and merge uses it.
 */
export const WORKER_WORKSPACE_UNAVAILABLE = "This worker workspace is not available.";

/** A worker path without a workspace key cannot be addressed, so it is never read through the project tree. */
export function workerWorkspaceUnavailableError(): LycaonApiError {
  return new LycaonApiError(WORKER_WORKSPACE_UNAVAILABLE, 404, "worker_workspace_not_found");
}
