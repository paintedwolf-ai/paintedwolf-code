import type { ApprovalTarget } from "../../api/types.ts";

/** Formats a local_port approval target from structured details when present. */
export function formatLocalPortTarget(target: ApprovalTarget): string {
  const details = target.details;
  if (!details || typeof details !== "object") return target.label;
  const port = typeof details.port === "number" ? details.port : undefined;
  const listen = details.listen === true;
  const connect = details.connect === true;
  if (port === undefined || (!listen && !connect)) return target.label;
  const portLabel = port > 0 ? `Port ${port}` : "Any local port";
  const direction =
    listen && connect ? "listen and connect" : listen ? "listen" : "connect";
  return `${portLabel} · ${direction}`;
}
