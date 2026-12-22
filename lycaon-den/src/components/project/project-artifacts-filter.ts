import type { VisualArtifactSource } from "../../api/types.ts";
import { VISUAL_ARTIFACT_SOURCE } from "../../api/vocab.generated.ts";

export type ArtifactSourceFilter = "all" | VisualArtifactSource;
/** `"all"` or a concrete session_id. */
export type ArtifactChatFilter = string;

export function artifactSourceLabel(source: VisualArtifactSource): string {
  switch (source) {
    case VISUAL_ARTIFACT_SOURCE.RENDER:
      return "Render";
    case VISUAL_ARTIFACT_SOURCE.CAPTURE:
      return "Capture";
    case VISUAL_ARTIFACT_SOURCE.FETCH:
      return "Fetch";
    case VISUAL_ARTIFACT_SOURCE.USER:
      return "User";
    case VISUAL_ARTIFACT_SOURCE.WORKSPACE:
      return "Workspace";
  }
}

export function shortChatLabel(sessionId: string): string {
  const id = sessionId.trim();
  if (id.length <= 8) return id || "chat";
  return id.slice(0, 8);
}
