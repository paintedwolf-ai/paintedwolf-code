import type { SourceWatchCoverage } from "../../api/types.ts";
import { SOURCE_WATCH_STATE } from "../../api/vocab.generated.ts";

/** Host coverage explains which outside changes may be absent from this view. */
export function sourceWatchNotice(coverage: SourceWatchCoverage | undefined): string | null {
  if (!coverage) return null;
  if (coverage.state === SOURCE_WATCH_STATE.LIVE) {
    return coverage.policy_unwatched ? "Some folders are refreshed on demand" : null;
  }
  if (coverage.watch_limit_reached) {
    return "Linux reached its file watch limit. Outside changes may be missing; free watches or ask an administrator to raise fs.inotify.max_user_watches, then reopen the file.";
  }
  switch (coverage.state) {
    case SOURCE_WATCH_STATE.PARTIAL:
      return "Outside changes in some folders are not watched";
    case SOURCE_WATCH_STATE.FAULTED:
      return "Watching for outside changes stopped; reopen the file to refresh";
    case SOURCE_WATCH_STATE.UNWATCHED:
      return "Outside changes to this file are not being watched yet";
  }
}
