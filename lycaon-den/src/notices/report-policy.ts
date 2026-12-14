import { LycaonApiError } from "../api/http.ts";
import { ClientNoticeError } from "./client-notices.ts";
import type { ClientNoticeKind } from "./client-notices.generated.ts";
import { BackendTransportError } from "../platform/connection/request-connectivity.ts";
import { API_ERROR_CODE } from "../api/vocab.generated.ts";

const CONNECTIVITY_NOTICE_KINDS: ReadonlySet<ClientNoticeKind> = new Set([
  "offline",
  "fetch_failure",
]);

/** Connectivity belongs to the stop screen; admission refusals are the transport's to absorb. */
export function shouldReportToNoticeRail(err: unknown): boolean {
  if (err instanceof LycaonApiError) {
    return (
      err.code !== API_ERROR_CODE.RATE_LIMITED &&
      err.code !== API_ERROR_CODE.SOURCE_VIEW_NOT_FOUND &&
      err.code !== API_ERROR_CODE.SOURCE_WORKSPACE_MISMATCH
    );
  }
  if (err instanceof BackendTransportError) {
    return err.reachability === "reachable";
  }
  if (err instanceof ClientNoticeError) {
    return !CONNECTIVITY_NOTICE_KINDS.has(err.kind);
  }
  // Unstamped TypeErrors have no safe display copy.
  return !(err instanceof TypeError);
}
