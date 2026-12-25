/** Recovery guidance keyed by native failure codes. */
export const UPDATE_ERROR_MESSAGES = {
  development_build: "Updates are unavailable in development builds. Install a packaged release to use automatic updates.",
  state_unavailable: "Update settings could not be opened. Restart the app and try again.",
  invalid_version: "This app has invalid version information. Download a fresh copy to update.",
  invalid_transition: "Another update action is in progress. Wait for it to finish and try again.",
  candidate_missing: "Check for updates again before installing.",
  candidate_changed: "The available update changed. Review it before installing.",
  package_managed: "Your package manager manages this installation. Use its upgrade command to update.",
  unpackaged_installation: "This copy was not installed from a package, so no update command is available. Install the .deb or .rpm package to receive update notices.",
  package_ownership_unknown: "The app could not confirm which package owns this installation, so it shows no package update command. Wait for any package operation to finish, then check again.",
  desktop_restart_required: "The installed package changed while the app was running, so updates were not checked. Quit Painted Wolf Code, finish any package operation, then open it again.",
  desktop_reinstall_required: "Painted Wolf Code can't verify this installation, so updates were not checked. Quit, finish any package operation, then open it. If this comes back, install the current package again.",
  nix_generation_unverified: "Painted Wolf Code can't verify this Nix generation, so updates were not checked. Quit, repair the Nix store or switch to another generation, then open it.",
  install_source_unavailable: "The app could not verify how it was installed. Reinstall it using the same method, then try again.",
  preferences_unavailable: "Update preferences could not be read or saved. Check storage permissions and available space, then try again.",
  journal_unavailable: "Update recovery information could not be read or saved. Check storage permissions and available space. Technical details may identify a record that needs recovery.",
  interrupted: "The update was interrupted. Check for updates to try again.",
  feed_rejected: "The update feed could not be verified. Installation is paused until a valid check succeeds.",
  check_failed: "Could not check for updates. Check your connection and try again. Your installed version is unaffected.",
  download_failed: "The update could not be downloaded. Check your connection and try again. Your installed version is unaffected.",
  verification_failed: "The update could not be verified and was not installed. Check for updates again. Your installed version is unaffected.",
  install_failed: "The update could not be installed. Check available space and app permissions, then try again. If the app cannot reopen, download a fresh copy.",
  invalid_release: "The update information is not valid for this app. Check for updates again later.",
  cancelled: "The update was cancelled. Your installed version is unaffected.",
  disk_space: "There is not enough free space to prepare this update.",
  unsupported_installation: "This installation needs permission or a supported location to update.",
  engine_stop_failed: "The engine did not stop cleanly. The update has been deferred.",
  release_withdrawn: "This update is no longer offered. Check for updates again.",
  recovery_required: "The update handoff could not be recorded. Close and reopen Painted Wolf Code to recover. If recovery fails, check available space and storage permissions.",
  activation_failed: "The update could not be activated. Retry the update or download a fresh copy.",
  service_unavailable: "The updater could not complete this action. Try again, or restart the app if the problem continues.",
} as const;

type UpdateErrorCode = keyof typeof UPDATE_ERROR_MESSAGES;
export type UpdateError = { code: UpdateErrorCode; detail?: string };

function isUpdateErrorCode(value: string): value is UpdateErrorCode {
  return Object.hasOwn(UPDATE_ERROR_MESSAGES, value);
}

export function updateError(error: unknown): UpdateError {
  if (typeof error === "object" && error !== null && "code" in error &&
    typeof error.code === "string" && isUpdateErrorCode(error.code)) {
    return {
      code: error.code,
      detail: "detail" in error && typeof error.detail === "string" ? error.detail : undefined,
    };
  }
  return { code: "service_unavailable", detail: error instanceof Error ? error.message : String(error) };
}
