import type { ApprovalTarget } from "../../api/types.ts";

/** Formats a local_port approval target from structured details when present. */
export function formatLocalPortTarget(target: ApprovalTarget): string {
  const details = target.details;
  if (!details || typeof details !== "object") return target.label;
  const anyPort = details.any_port === true;
  const port = typeof details.port === "number" ? details.port : undefined;
  const listen = details.listen === true;
  const connect = details.connect === true;
  if (!listen && !connect) return target.label;
  let portLabel: string;
  if (anyPort) {
    if (port !== undefined && port !== 0) return target.label;
    portLabel = "Any local port";
  } else {
    if (port === undefined || !Number.isInteger(port) || port < 1 || port > 65535) {
      return target.label;
    }
    portLabel = `Port ${port}`;
  }
  const direction =
    listen && connect ? "listen and connect" : listen ? "listen" : "connect";
  return `${portLabel} · ${direction}`;
}
