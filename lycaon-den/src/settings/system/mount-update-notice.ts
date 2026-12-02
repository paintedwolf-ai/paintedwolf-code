import { createEffect, createRoot } from "solid-js";
import { APP_SCOPE } from "../../notices/notice-scope.ts";
import type { NoticeStore } from "../../notices/notice-store.ts";
import { CLIENT_NOTICES } from "../../notices/client-notices.generated.ts";
import { nativeUpdateState, type createUpdateState } from "./update-state.ts";
import type { NativeUpdateState } from "./update-service.ts";

const codes = ["update_available", "package_update_listed", "update_ready", "update_failed", "update_feed_rejected"] as const;
type UpdateNotice = (typeof codes)[number];

function noticeFor(state: NativeUpdateState | null): UpdateNotice | undefined {
  if (!state || state.capabilities.blocked_reason === "development_build") return undefined;
  if (state.last_error?.code === "feed_rejected") return "update_feed_rejected";
  if (state.capabilities.can_restart_to_update && state.offer_confirmed_at !== null) return "update_ready";
  if (state.installation === "failed" && state.last_error && state.last_error.code !== "check_failed" && state.last_error.code !== "cancelled") return "update_failed";
  if (state.install_source === "system_package") {
    // The host selects candidates through the native policy, so pins and priorities are already
    // applied; an explicit hold or ignore rule must be observed absent.
    const source = state.package?.source;
    return source?.availability === "candidate_found"
      && source.owner === "system_package_manager" && source.held === false
      && source.candidate?.newer_than_installed === true
      ? "package_update_listed" : undefined;
  }
  if (state.candidate?.rollout_eligibility !== "eligible") return undefined;
  if (state.install_source === "homebrew_cask") return "update_available";
  if (!state.automatic_updates_enabled && state.capabilities.can_download) return "update_available";
  return undefined;
}

// A notice is about one release: the staged or committed one when there is one, else the offer.
function noticeIdentity(state: NativeUpdateState | null, code: UpdateNotice): string {
  if (code === "package_update_listed") {
    const installed = state?.package;
    const candidate = installed?.source.candidate;
    return JSON.stringify([code, installed?.family, installed?.name, candidate?.version,
      candidate?.architecture, candidate?.repositories]);
  }
  return `${state?.staged_release_id ?? state?.candidate?.release_id}:${code}`;
}

export function mountUpdateNotice(options: {
  notices: NoticeStore;
  updates?: ReturnType<typeof createUpdateState>;
}): () => void {
  const updates = options.updates ?? nativeUpdateState;
  return createRoot((dispose) => {
    createEffect(() => updates, (current) => current.mount());
    let published: string | undefined;
    createEffect(updates.state, (state) => {
      const code = noticeFor(state);
      const identity = code ? noticeIdentity(state, code) : undefined;
      if (identity === published) return;
      published = identity;
      for (const previous of codes) options.notices.withdraw(previous, APP_SCOPE);
      if (!code) return;
      const copy = CLIENT_NOTICES[code];
      options.notices.publish({
        code, severity: code === "update_failed" || code === "update_feed_rejected" ? "warning" : "info",
        title: copy.title, message: copy.message, suggestedAction: copy.suggestedAction,
      }, APP_SCOPE);
    });
    return dispose;
  });
}
