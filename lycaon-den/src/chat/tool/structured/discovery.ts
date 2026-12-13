import { presentedToolName } from "../presented-tool-name.ts";
import { DISCOVERY_TOOLS } from "../tool-presentation.generated.ts";

const DISCOVERY_TOOL_SET = new Set<string>(DISCOVERY_TOOLS);

/** Reports whether the tool browses deferred tool or skill catalogs. */
export function isDiscoveryTool(tool: string): boolean {
  return DISCOVERY_TOOL_SET.has(presentedToolName(tool));
}

/** A `need` carrying a discovery cursor browses the catalog rather than naming a tool. */
export function isDiscoveryRequest(tool: string, args: Record<string, unknown> | undefined): boolean {
  return isDiscoveryTool(tool) && typeof args?.need === "string" && args.need.trim().startsWith("discovery:");
}
