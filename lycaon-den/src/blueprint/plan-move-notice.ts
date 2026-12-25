import { isApiErrorCode } from "../api/http.ts";
import { API_ERROR_CODE } from "../api/vocab.generated.ts";
import { reportProjectNoticeError } from "../notices/notice-store.ts";

/** Reports a plan that is between two paths to its project, with the step that ends it. */
export function reportUnfinishedPlanMove(err: unknown, projectId: string): boolean {
  if (!isApiErrorCode(err, [API_ERROR_CODE.BLUEPRINT_MOVE_UNFINISHED])) return false;
  reportProjectNoticeError(err, projectId);
  return true;
}
