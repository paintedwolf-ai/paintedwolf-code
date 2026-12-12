import { RETIRED_TOOL_PRESENTED_AS } from "./tool-presentation.generated.ts";

/** Resolves a saved tool name to the catalog entry that presents it. */
export function presentedToolName(tool: string): string {
  const name = tool.trim().toLowerCase();
  return RETIRED_TOOL_PRESENTED_AS[name] ?? name;
}
