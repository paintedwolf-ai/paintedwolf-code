import { SEARCH_HIT_KIND } from "../../api/vocab.generated.ts";
import type { SearchHit } from "../../api/types.ts";
import {
  basenameOfPath,
  longestMatchingRoot,
  relativeUnderRoot,
  resolveProjectFile,
  type ResolveProjectRoot,
} from "../../api/project-path.ts";
import { searchHitDisplay } from "../../search/search-hit-display.ts";
import type { ChatAttachmentRef } from "./add-to-chat.ts";

export type ResolvedSearchHitPath = {
  rootId: string;
  rootPath: string;
  relativePath: string;
};

/**
 * Resolves a search hit path against attached project roots.
 * When an explicit root id is present, resolution is restricted to that root
 * and fails closed (returns null) if the root is not attached.
 */
export function resolveSearchHitPath(
  path: string,
  explicitRootId: string | undefined,
  rootRefs: readonly ResolveProjectRoot[],
): ResolvedSearchHitPath | null {
  const trimmedPath = path.trim();
  if (!trimmedPath || rootRefs.length === 0) return null;
  const explicit = explicitRootId?.trim();
  const candidates = explicit
    ? rootRefs.filter((root) => root.id === explicit)
    : rootRefs;
  if (candidates.length === 0) return null;
  const resolved = resolveProjectFile({ roots: candidates }, trimmedPath);
  if ("error" in resolved) return null;
  const containingRoot = longestMatchingRoot(resolved.absolutePath, candidates);
  if (!containingRoot) return null;
  const rel = relativeUnderRoot(resolved.absolutePath, containingRoot.path);
  if (rel == null) return null;
  return {
    rootId: containingRoot.id,
    rootPath: containingRoot.path,
    relativePath: rel,
  };
}

// Returns null without host-resolvable coordinates.
export function chatRefForSearchHit(
  hit: SearchHit,
  rootRefs: readonly ResolveProjectRoot[],
): ChatAttachmentRef | null {
  const projectId = hit.project_id?.trim() ?? "";
  if (!projectId) return null;

  const display = searchHitDisplay(hit);
  const openPath = display.openPath?.path?.trim();
  const explicitRootId = hit.root_id?.trim() || undefined;
  if (openPath && rootRefs.length > 0) {
    const resolved = resolveSearchHitPath(openPath, explicitRootId, rootRefs);
    if (resolved) {
      return {
        kind: "path-file",
        projectId,
        rootId: resolved.rootId,
        path: resolved.relativePath,
        name: basenameOfPath(
          resolved.relativePath === "." ? resolved.rootPath : resolved.relativePath,
        ),
      };
    }
    if (explicitRootId) return null;
  }

  const sourceRef = hit.source_ref?.trim() ?? "";
  if (hit.hit_kind === SEARCH_HIT_KIND.ARTIFACT && sourceRef) {
    return {
      kind: "artifact",
      projectId,
      artifactId: sourceRef,
      name: display.title,
    };
  }

  const sessionId = hit.session_id?.trim() ?? "";
  const hitKind = (hit.hit_kind ?? "").trim();
  if (!sourceRef || !sessionId || !hitKind) return null;

  return {
    kind: "search-hit",
    projectId,
    sessionId,
    sourceRef,
    hitKind,
    name: display.title,
  };
}

export type ToolRawAddCoords = {
  projectId: string;
  sessionId: string;
  toolCallId: string;
  name?: string;
};

// Tool raw refs use the same coordinates as search navigation.
export function chatRefForToolRaw(
  coords: ToolRawAddCoords,
): ChatAttachmentRef | null {
  const projectId = coords.projectId.trim();
  const sessionId = coords.sessionId.trim();
  const toolCallId = coords.toolCallId.trim();
  if (!projectId || !sessionId || !toolCallId) return null;
  const name = coords.name?.trim() || toolCallId;
  return {
    kind: "search-hit",
    projectId,
    sessionId,
    sourceRef: toolCallId,
    hitKind: "tool",
    name,
  };
}
