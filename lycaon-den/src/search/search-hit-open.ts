import type { SearchHit } from "../api/types.ts";
import { resolveSearchHitOpenAction } from "./search-hit-display.ts";
import {
  lookupOpenSourceProjectRoots,
  openSourceLocation,
} from "../platform/navigation/open-source.ts";
import {
  displaySourcePath,
  exactRootAddress,
  resolveExactProjectFile,
} from "../api/project-path.ts";
import { confirmAndOpenExternalLink } from "../platform/desktop/external-link.ts";

// Chat-targeted hits with a session navigate to chat first; file and URL targets bypass transcript navigation.
export function openSearchHit(
  hit: SearchHit,
  navigate: (hit: SearchHit) => void,
): void {
  const action = resolveSearchHitOpenAction(hit);
  switch (action.kind) {
    case "file": {
      const hitRootId = action.rootId?.trim();
      const resolved = !hitRootId
        ? resolveExactProjectFile(
            { roots: lookupOpenSourceProjectRoots(action.projectId) },
            action.path,
          )
        : null;
      const rootId =
        hitRootId || (resolved && !("error" in resolved) ? resolved.rootId : undefined);
      void openSourceLocation({
        intent: "transient",
        projectId: action.projectId,
        address: rootId
          ? exactRootAddress(rootId, action.path)
          : displaySourcePath(action.path),
        entryKind: "file",
        line: action.line,
        focus: true,
      });
      return;
    }
    case "url":
      void confirmAndOpenExternalLink(action.url);
      return;
    case "chat":
    case "navigate":
      navigate(hit);
      return;
  }
}
