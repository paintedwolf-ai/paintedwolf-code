import type { SearchHit } from "../api/types.ts";
import { resolveSearchHitOpenAction } from "./search-hit-display.ts";
import { openSourceLocation } from "../platform/navigation/open-source.ts";
import { confirmAndOpenExternalLink } from "../platform/desktop/external-link.ts";

// Chat-targeted hits with a session navigate to chat first; file and URL targets bypass transcript navigation.
export function openSearchHit(
  hit: SearchHit,
  navigate: (hit: SearchHit) => void,
): void {
  const action = resolveSearchHitOpenAction(hit);
  switch (action.kind) {
    case "file":
      void openSourceLocation({
        intent: "transient",
        projectId: action.projectId,
        rootId: action.rootId,
        path: action.path,
        entryKind: "file",
        line: action.line,
        focus: true,
      });
      return;
    case "url":
      void confirmAndOpenExternalLink(action.url);
      return;
    case "chat":
    case "navigate":
      navigate(hit);
      return;
  }
}
