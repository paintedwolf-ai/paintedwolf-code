import { LycaonApiError } from "../api/http.ts";
import { API_ERROR_CODE } from "../api/vocab.generated.ts";

/** True when a save was refused because the stored settings are newer than the edited ones. */
export function settingsChangedMeanwhile(err: unknown): boolean {
  return err instanceof LycaonApiError && err.code === API_ERROR_CODE.SETTINGS_CHANGED;
}
