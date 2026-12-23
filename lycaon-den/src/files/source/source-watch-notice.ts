import type { SourceWatchCoverage } from "../../api/types.ts";
import { SOURCE_WATCH_STATE } from "../../api/vocab.generated.ts";

const WATCH_LIMIT_NOTICE =
  "Linux reached its file watch limit. Outside changes may be missing; free watches or ask an administrator to raise fs.inotify.max_user_watches, then reopen the file.";

/** Host coverage explains which outside changes may be absent from this view. */
export function sourceWatchNotice(coverage: SourceWatchCoverage | undefined): string | null {
  if (!coverage) return null;
  switch (coverage.state) {
    case SOURCE_WATCH_STATE.LIVE:
      return coverage.policy_unwatched ? "Some folders are refreshed on demand" : null;
    case SOURCE_WATCH_STATE.PARTIAL:
      return coverage.watch_limit_reached
        ? WATCH_LIMIT_NOTICE
        : "Outside changes in some folders are not watched";
    case SOURCE_WATCH_STATE.FAULTED:
      return coverage.watch_limit_reached
        ? WATCH_LIMIT_NOTICE
        : "Watching for outside changes stopped; reopen the file to refresh";
    case SOURCE_WATCH_STATE.UNWATCHED:
      return coverage.watch_limit_reached
        ? WATCH_LIMIT_NOTICE
        : "Outside changes to this file are not being watched yet";
    default:
      coverage.state satisfies never;
      return "Outside changes to this file may not be watched";
  }
}
