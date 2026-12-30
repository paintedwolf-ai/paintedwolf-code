import { createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { getLycaonClient } from "../connection/app-connection.ts";
import { preflightReport, setPreflightReport } from "./preflight-report.ts";

const [refreshing, setRefreshing] = createSignal(false);
const [refreshFailed, setRefreshFailed] = createSignal(false);

export type PreflightRefreshOutcome = "refreshed" | "unavailable";

let inFlight: { client: LycaonClient; promise: Promise<PreflightRefreshOutcome> } | null = null;

export function preflightRefreshing(): boolean {
  return refreshing();
}

export function preflightRefreshFailed(): boolean {
  return refreshFailed();
}

/** Concurrent reads from the same backend share a request. */
export function refreshPreflight(): Promise<PreflightRefreshOutcome> {
  const client = getLycaonClient();
  if (!client) {
    setRefreshFailed(true);
    return Promise.resolve("unavailable");
  }
  if (inFlight?.client === client) return inFlight.promise;

  setRefreshing(true);
  const flight = { client, promise: Promise.resolve<PreflightRefreshOutcome>("unavailable") };
  flight.promise = (async () => client.getPreflight())()
    .then((next) => {
      if (inFlight !== flight || getLycaonClient() !== client) {
        if (inFlight === flight) setRefreshFailed(true);
        return "unavailable" as const;
      }
      setPreflightReport(next);
      setRefreshFailed(false);
      return "refreshed" as const;
    })
    .catch(() => {
      if (inFlight === flight) setRefreshFailed(true);
      return "unavailable" as const;
    })
    .finally(() => {
      if (inFlight !== flight) return;
      setRefreshing(false);
      inFlight = null;
    });
  inFlight = flight;
  return flight.promise;
}

/** Attachment limits come from readiness; a file offered before it arrives waits for it. */
export async function attachmentCapabilitiesLoaded(): Promise<boolean> {
  if (preflightReport()?.attachment_capabilities) return true;
  await refreshPreflight();
  return preflightReport()?.attachment_capabilities != null;
}

export function resetPreflightStore(): void {
  inFlight = null;
  setPreflightReport(undefined);
  setRefreshing(false);
  setRefreshFailed(false);
}
