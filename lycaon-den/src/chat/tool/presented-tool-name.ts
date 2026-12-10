import { RETIRED_TOOL_PRESENTED_AS } from "./tool-presentation.generated.ts";

/** The tool whose presentation a call uses: a retired tool that saved transcripts still carry is presented as its successor. */
export function presentedToolName(tool: string): string {
  const name = tool.trim().toLowerCase();
  return RETIRED_TOOL_PRESENTED_AS[name] ?? name;
}
