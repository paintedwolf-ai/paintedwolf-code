import type { SourceWatchCoverage } from "../../api/types.ts";

const WATCH_LIMIT_NOTICE =
  "Linux reached its file watch limit. Outside changes may be missing; free watches or ask an administrator to raise fs.inotify.max_user_watches, then reopen the file.";

/** Host coverage explains which outside changes may be absent from this view. */
export function sourceWatchNotice(coverage: SourceWatchCoverage | undefined): string | null {
  if (!coverage) return null;
  switch (coverage.state) {
    case "live":
      return coverage.policy_unwatched ? "Some folders are refreshed on demand" : null;
    case "partial":
      return coverage.watch_limit_reached
        ? WATCH_LIMIT_NOTICE
        : "Outside changes in some folders are not watched";
    case "faulted":
      return coverage.watch_limit_reached
        ? WATCH_LIMIT_NOTICE
        : "Watching for outside changes stopped; reopen the file to refresh";
    case "unwatched":
      return coverage.watch_limit_reached
        ? WATCH_LIMIT_NOTICE
        : "Outside changes to this file are not being watched yet";
    default:
      coverage.state satisfies never;
      return "Outside changes to this file may not be watched";
  }
}
