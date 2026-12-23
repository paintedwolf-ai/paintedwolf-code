import { LycaonApiError } from "../../api/http.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";

/** The host no longer has this chat. Other 404s name something inside it. */
export function isSessionNotFoundError(err: unknown): boolean {
  return err instanceof LycaonApiError && err.code === API_ERROR_CODE.SESSION_NOT_FOUND;
}

export function isScanNotFoundError(err: unknown): boolean {
  return err instanceof LycaonApiError && err.code === API_ERROR_CODE.SCAN_NOT_FOUND;
}
