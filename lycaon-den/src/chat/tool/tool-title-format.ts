import { catalogOwn, presentedToolName } from "./presented-tool-name.ts";
import {
  TOOL_CHICKLET_TITLE_KEYS,
  TOOL_TITLE_FORMATS,
} from "./tool-presentation.generated.ts";
import { TOOL_TITLE_FORMAT } from "./tool-presentation-vocab.ts";

function displayLine(value: string): string | undefined {
  for (const line of value.split("\n")) {
    const trimmed = line.trim();
    if (trimmed) return trimmed;
  }
  return undefined;
}

export function titleArgument(value: unknown): string | undefined {
  if (typeof value === "string" && value.trim()) return displayLine(value);
  if (!Array.isArray(value)) return undefined;
  const labels: string[] = [];
  for (const entry of value) {
    if (typeof entry === "string") {
      const line = displayLine(entry);
      if (line) labels.push(line);
    } else if (entry && typeof entry === "object") {
      const from = typeof entry.from === "string" ? displayLine(entry.from) : undefined;
      const to = typeof entry.to === "string" ? displayLine(entry.to) : undefined;
      const id = typeof entry.id === "string" ? displayLine(entry.id) : undefined;
      const state = typeof entry.state === "string" ? displayLine(entry.state) : undefined;
      const label = typeof entry.label === "string" ? displayLine(entry.label) : undefined;
      if (from) labels.push(to ? `${from} → ${to}` : from);
      else if (id && state) labels.push(`${id} → ${state}`);
      else if (id && label) labels.push(`${id} · ${label}`);
      else if (label) labels.push(label);
    }
  }
  const first = labels[0];
  if (labels.length < 2 || first === undefined) return first;
  const suffix = ` +${labels.length - 1} more`;
  return truncateTitle(first, 96 - suffix.length) + suffix;
}

export function truncateTitle(text: string, max = 96): string {
  const trimmed = text.trim();
  // Slice code points to keep characters intact.
  const chars = Array.from(trimmed);
  if (chars.length <= max) return trimmed;
  return `${chars.slice(0, max - 1).join("")}…`;
}

export function compositeToolTitle(tool: string, args: Record<string, unknown>): string | null {
  const presented = presentedToolName(tool);
  const format = catalogOwn(TOOL_TITLE_FORMATS, presented);
  if (format === undefined) return null;
  const text = (key: string) => titleArgument(args[key]) ?? "";
  switch (format) {
    case TOOL_TITLE_FORMAT.PAIR: {
      const keys = catalogOwn(TOOL_CHICKLET_TITLE_KEYS, presented);
      const a = keys?.[0] ? text(keys[0]) : "";
      const b = keys?.[1] ? text(keys[1]) : "";
      return a && b ? pairTitle(a, " → ", b) : a || b;
    }
    case TOOL_TITLE_FORMAT.COMMAND_PIPELINE: {
      if (text("command")) return text("command");
      const stages: string[] = [];
      if (Array.isArray(args.pipeline)) {
        for (const value of args.pipeline) {
          const line = typeof value === "string" ? displayLine(value) : undefined;
          if (line) stages.push(line);
        }
      }
      const suffix = stages.length > 2 ? ` +${stages.length - 2} ${stages.length === 3 ? "stage" : "stages"}` : "";
      const first = stages[0] ?? "";
      const second = stages[1];
      return second ? pairTitle(first, " | ", second, 96 - suffix.length) + suffix : first;
    }
    case TOOL_TITLE_FORMAT.PAGE_ACT:
    case TOOL_TITLE_FORMAT.RECALL:
    case TOOL_TITLE_FORMAT.WAIT:
      return null;
    default:
      format satisfies never;
      return null;
  }
}

function pairTitle(left: string, separator: string, right: string, limit = 96): string {
  const available = limit - Array.from(separator).length;
  let leftLimit = Math.floor(available / 2);
  let rightLimit = available - leftLimit;
  const leftLength = Array.from(left).length;
  const rightLength = Array.from(right).length;
  if (leftLength < leftLimit) rightLimit += leftLimit - leftLength;
  if (rightLength < rightLimit) leftLimit = available - rightLength;
  return truncateTitle(left, leftLimit) + separator + truncateTitle(right, rightLimit);
}
