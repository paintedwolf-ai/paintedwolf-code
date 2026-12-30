import { overlayRel } from "../platform/files/overlay-dir.ts";

const BLUEPRINT_DIR = overlayRel("blueprints");
const BLUEPRINT_ROOT = `${BLUEPRINT_DIR}/`;

/** Bound blueprint path under the convention root, or empty when unbound. */
export function boundBlueprintRelPath(blueprintPath?: string | null): string {
  const bound = blueprintPath?.trim() ?? "";
  if (!bound || bound.startsWith("/") || bound.includes(":")) {
    return "";
  }
  const parts = bound.split("/");
  if (parts.some((part) => part === "" || part === "..")) {
    return "";
  }
  if (!bound.startsWith(BLUEPRINT_ROOT) || !bound.toLowerCase().endsWith(".md")) {
    return "";
  }
  if (bound === BLUEPRINT_DIR || bound === `${BLUEPRINT_DIR}.md`) {
    return "";
  }
  return bound;
}
