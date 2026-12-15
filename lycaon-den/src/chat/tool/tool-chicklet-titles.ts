/** Resolves one-line tool card subtitles from catalog metadata. */

import { isDiscoveryRequest } from "./structured/discovery.ts";
import { titleArgument, truncateTitle, compositeToolTitle } from "./tool-title-format.ts";
import { presentedToolName } from "./presented-tool-name.ts";
import {
  FALLBACK_CHICKLET_TITLE_KEYS,
  TOOL_CHICKLET_TITLE_KEYS,
  TOOL_TITLE_FALLBACKS,
} from "./tool-presentation.generated.ts";

const RECALL_TOOL = "recall";
const PAGE_ACT_TOOL = "page_act";

/** Returns declared keys or the catalog fallback for runtime tools. */
function chickletKeysForTool(tool: string): {
  keys: readonly string[];
  declared: boolean;
} {
  const mapped = TOOL_CHICKLET_TITLE_KEYS[presentedToolName(tool)];
  if (mapped) return { keys: mapped, declared: true };
  return { keys: FALLBACK_CHICKLET_TITLE_KEYS, declared: false };
}

/** Declared keys only, in their declared order. */
function firstStringArg(
  args: Record<string, unknown>,
  keys: readonly string[],
): string | undefined {
  for (const key of keys) {
    const fromKey = titleArgument(args[key]);
    if (fromKey) return fromKey;
  }
  return undefined;
}

/** Cross-chat recall subtitles lead with their wider scope. */
const RECALL_WIDEN_LABELS: Record<string, string> = {
  project: "all chats in this project",
  all: "all chats, all projects",
};

function recallToolChickletTitle(
  args: Record<string, unknown>,
): string | undefined {
  const record = args.record;
  if (record && typeof record === "object" && !Array.isArray(record)) {
    const rec = record as Record<string, unknown>;
    const view = titleArgument(rec.view);
    const params =
      rec.params && typeof rec.params === "object" && !Array.isArray(rec.params)
        ? (rec.params as Record<string, unknown>)
        : undefined;
    const target = params
      ? (titleArgument(params.handle) ?? titleArgument(params.id))
      : undefined;
    if (view && target) return truncateTitle(`${view} · ${target}`, 96);
    if (view) return truncateTitle(view);
  }
  const query = titleArgument(args.query);
  const widen =
    typeof args.widen === "string" ? args.widen.trim().toLowerCase() : "";
  const scope = RECALL_WIDEN_LABELS[widen];
  if (scope && query) return truncateTitle(`${scope} · ${query}`, 96);
  if (scope) return scope;
  return query ? truncateTitle(query) : undefined;
}

const WAIT_TOOL = "wait";

const WAIT_CHICKLET_PRIORITY = [
  "process_done",
  "output_idle",
  "http_ready",
  "port_ready",
  "overlay_promote_pending",
  "scan_done",
  "all_workers_idle",
  "next_worker_done",
] as const;

function waitConditionTitle(
  kind: (typeof WAIT_CHICKLET_PRIORITY)[number],
  entry: Record<string, unknown>,
): string {
  switch (kind) {
    case "process_done":
      return "Waiting for a command to finish";
    case "output_idle":
      return "Waiting for command output to settle";
    case "http_ready": {
      const url = titleArgument(entry.url);
      return url
        ? truncateTitle(`Waiting for a service · ${url}`, 96)
        : "Waiting for a service";
    }
    case "port_ready": {
      const port =
        typeof entry.port === "number" &&
        Number.isFinite(entry.port) &&
        entry.port > 0
          ? String(Math.trunc(entry.port))
          : titleArgument(entry.port);
      const host = titleArgument(entry.host) ?? "localhost";
      return port
        ? truncateTitle(`Waiting for a port · ${host}:${port}`, 96)
        : "Waiting for a port";
    }
    case "overlay_promote_pending":
      return "Waiting to combine results";
    case "scan_done":
      return "Waiting for search to finish";
    case "all_workers_idle":
    case "next_worker_done":
      return "Waiting for workers";
  }
}

/** Named reasons win; default "Waiting" yields to condition details. */
function waitToolChickletTitle(
  args: Record<string, unknown>,
): string | undefined {
  const reason = titleArgument(args.reason);
  if (reason && reason.toLowerCase() !== "waiting") {
    return truncateTitle(reason);
  }
  const conditions = Array.isArray(args.conditions) ? args.conditions : [];
  for (const kind of WAIT_CHICKLET_PRIORITY) {
    for (const raw of conditions) {
      if (!raw || typeof raw !== "object" || Array.isArray(raw)) continue;
      const entry = raw as Record<string, unknown>;
      if (entry.kind === kind) return waitConditionTitle(kind, entry);
    }
  }
  return reason ? truncateTitle(reason) : undefined;
}

/** Page action subtitles summarize the first material step instead of the page handle. */
function pageActChickletTitle(
  args: Record<string, unknown>,
): string | undefined {
  const steps = Array.isArray(args.actions) ? args.actions : [];
  const material: string[] = [];
  for (const step of steps) {
    if (!step || typeof step !== "object" || Array.isArray(step)) continue;
    const title = pageActStepTitle(step as Record<string, unknown>);
    if (title) material.push(title);
  }
  const first = material[0];
  if (!first) return undefined;
  const rest = material.length - 1;
  const line = rest > 0 ? `${first} +${rest} more` : first;
  return truncateTitle(args.record ? `${line} · recorded` : line, 96);
}

function pageActLocator(rec: Record<string, unknown>): string | undefined {
  return (
    titleArgument(rec.label) ??
    titleArgument(rec.text) ??
    titleArgument(rec.testid) ??
    titleArgument(rec.selector) ??
    titleArgument(rec.role)
  );
}

function pageActStepTitle(rec: Record<string, unknown>): string | undefined {
  const type = typeof rec.type === "string" ? rec.type.trim() : "";
  switch (type) {
    case "":
    case "wait":
    case "wait_for":
      return undefined;
    case "press":
      return `press ${titleArgument(rec.key) ?? ""}`.trim();
    case "drag": {
      const from = pageActLocator(rec);
      const to = rec.to && typeof rec.to === "object" ? pageActLocator(rec.to as Record<string, unknown>) : undefined;
      return [`drag${from ? ` ${from}` : ""}`, to].filter(Boolean).join(" → ");
    }
    case "scroll":
      return `scroll ${pageActLocator(rec) ?? "page"}`;
    case "route": {
      const routes = Array.isArray(rec.routes) ? rec.routes : [];
      const first = routes[0] && typeof routes[0] === "object" ? titleArgument((routes[0] as Record<string, unknown>).url) : undefined;
      if (!first) return "route";
      return routes.length > 1 ? `route ${first} +${routes.length - 1}` : `route ${first}`;
    }
    case "type":
      return `type ${titleArgument(rec.value) ?? ""}`.trim();
    default: {
      const target = pageActLocator(rec) ?? titleArgument(rec.value);
      return target ? `${type} ${target}` : type;
    }
  }
}

/** Resolves a one-line subtitle from a tool call. */
export function resolveChickletTitle(
  tool: string,
  args?: Record<string, unknown>,
): string | undefined {
  args ??= {};
  if (isDiscoveryRequest(tool, args)) return "Available catalog";
  if (tool.toLowerCase() === RECALL_TOOL) {
    return recallToolChickletTitle(args);
  }
  if (tool.toLowerCase() === WAIT_TOOL) {
    return waitToolChickletTitle(args);
  }
  if (tool.toLowerCase() === PAGE_ACT_TOOL) {
    return pageActChickletTitle(args);
  }
  const composite = compositeToolTitle(tool.toLowerCase(), args);
  if (composite !== null) return composite ? truncateTitle(composite) : undefined;
  const { keys, declared } = chickletKeysForTool(tool);
  const primary = firstStringArg(args, keys);
  if (primary) return truncateTitle(primary);
  // Declared tools use only their named title arguments.
  if (declared) return TOOL_TITLE_FALLBACKS[presentedToolName(tool)];
  const loose = titleArgument(args.description);
  return loose ? truncateTitle(loose) : undefined;
}
