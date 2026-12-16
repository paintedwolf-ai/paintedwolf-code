import { LycaonApiError } from "../../api/http.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";

export class SourceWorkspaceMismatchError extends Error {
  constructor(
    readonly expectedWorkspaceId: string,
    readonly actualWorkspaceId: string,
  ) {
    super("The source workspace changed while files were loading.");
    this.name = "SourceWorkspaceMismatchError";
  }
}

export function workspaceMismatchId(error: unknown): string {
  if (error instanceof SourceWorkspaceMismatchError) {
    return typeof error.actualWorkspaceId === "string"
      ? error.actualWorkspaceId.trim()
      : "";
  }
  if (
    error instanceof LycaonApiError &&
    error.code === API_ERROR_CODE.SOURCE_WORKSPACE_MISMATCH &&
    typeof error.details?.actual_workspace_id === "string"
  ) {
    return error.details.actual_workspace_id.trim();
  }
  return "";
}
