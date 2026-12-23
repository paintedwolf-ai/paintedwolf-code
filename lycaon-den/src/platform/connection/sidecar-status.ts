import type { SidecarStatus } from "../../store/app-state-model.ts";

const SIDECAR_STATUS_META = {
  connected: { established: true, reachable: true, disconnected: false },
  connecting: { established: false, reachable: true, disconnected: false },
  reconnecting: { established: true, reachable: true, disconnected: true },
  disconnected: { established: false, reachable: false, disconnected: true },
} as const satisfies Record<SidecarStatus, { established: boolean; reachable: boolean; disconnected: boolean }>;

/** Sidecar SSE has completed at least one handshake. */
export function isSidecarEstablished(status: SidecarStatus): boolean {
  return SIDECAR_STATUS_META[status].established;
}

/**
 * Sidecar is reachable for HTTP calls and live chat chrome.
 * Includes first-connect "connecting" so boot/resubscribe handshakes do not flash offline.
 */
export function isBackendReachable(status: SidecarStatus): boolean {
  return SIDECAR_STATUS_META[status].reachable;
}

/** True when the live stream is disconnected or attempting to reconnect. */
export function isSidecarDisconnected(status: SidecarStatus): boolean {
  return SIDECAR_STATUS_META[status].disconnected;
}
