import { createSignal } from "solid-js";
import type { PreflightReport } from "../../api/types.ts";

let report: PreflightReport | undefined;
const [reportRevision, bumpReportRevision] = createSignal(0);

/** Undefined means readiness has not been read. */
export function preflightReport(): PreflightReport | undefined {
  reportRevision();
  return report;
}

/** The refresh path publishes each host answer here. */
export function setPreflightReport(next: PreflightReport | undefined): void {
  if (report === next) return;
  report = next;
  bumpReportRevision(revision => revision + 1);
}
