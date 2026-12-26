import type { SearchHit } from "../api/types.ts";
import { searchHitDisplay } from "./search-hit-display.ts";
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

// File and URL targets bypass transcript navigation.
export function openSearchHit(
  hit: SearchHit,
  navigate: (hit: SearchHit) => void,
): void {
  const display = searchHitDisplay(hit);
  const projectId = hit.project_id?.trim() ?? "";
  if (display.openPath && projectId) {
    const hitRootId = hit.root_id?.trim();
    const resolved = !hitRootId
      ? resolveExactProjectFile(
          { roots: lookupOpenSourceProjectRoots(projectId) },
          display.openPath.path,
        )
      : null;
    const rootId = hitRootId || (resolved && !("error" in resolved) ? resolved.rootId : undefined);
    void openSourceLocation({
      intent: "transient",
      projectId,
      address: rootId
        ? exactRootAddress(rootId, display.openPath.path)
        : displaySourcePath(display.openPath.path),
      entryKind: "file",
      line: display.openPath.line,
      focus: true,
    });
    return;
  }
  if (display.openUrl) {
    void confirmAndOpenExternalLink(display.openUrl);
    return;
  }
  navigate(hit);
}
