import { TOOL_RETIREMENT_SUCCESSORS } from "./tool-presentation.generated.ts";

/** Returns an own entry from a presentation catalog record, ignoring inherited keys. */
export function catalogOwn<T>(
  record: Readonly<Record<string, T>>,
  key: string,
): T | undefined {
  return Object.hasOwn(record, key) ? record[key] : undefined;
}

/** Resolves a saved tool name to the catalog entry that presents it. */
export function presentedToolName(tool: string): string {
  const name = tool.trim().toLowerCase();
  return catalogOwn(TOOL_RETIREMENT_SUCCESSORS, name) ?? name;
}
