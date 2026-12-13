import { TOOL_RETIREMENT_SUCCESSORS } from "./tool-presentation.generated.ts";

/** Resolves a saved tool name to the catalog entry that presents it. */
export function presentedToolName(tool: string): string {
  const name = tool.trim().toLowerCase();
  return TOOL_RETIREMENT_SUCCESSORS[name] ?? name;
}
