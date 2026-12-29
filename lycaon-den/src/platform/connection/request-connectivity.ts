type BackendReachabilityObserver = {
  reachable: () => void;
  unreachable: () => void;
};

const UNSCOPED = Symbol("unscoped-reachability");

let observer: BackendReachabilityObserver | null = null;
let activeConnection: object | null | typeof UNSCOPED = UNSCOPED;
let revision = 0;

export function setBackendReachabilityObserver(
  next: BackendReachabilityObserver | null,
): void {
  revision++;
  observer = next;
  activeConnection = UNSCOPED;
}

export function setActiveReachabilityConnection(
  connection: object | null,
): void {
  revision++;
  activeConnection = connection;
}

function isCurrentReachabilityConnection(connection?: object): boolean {
  return (
    connection === undefined ||
    activeConnection === UNSCOPED ||
    connection === activeConnection
  );
}

export function noteBackendReachable(connection?: object): void {
  if (!isCurrentReachabilityConnection(connection)) return;
  revision++;
  observer?.reachable();
}

export function noteBackendUnreachable(connection?: object): void {
  if (!isCurrentReachabilityConnection(connection)) return;
  revision++;
  observer?.unreachable();
}

type BackendReachability = "reachable" | "unreachable";

/** BackendTransportError records the independent reachability probe. */
export class BackendTransportError extends Error {
  readonly cause: unknown;
  readonly reachability: BackendReachability;

  request?: { requestId: string; method: string; route: string; startedAt: number };
  constructor(cause: unknown, reachability: BackendReachability, readonly responseStatus?: number) {
    super("The backend request could not be completed.");
    this.name = "BackendTransportError";
    this.cause = cause;
    this.reachability = reachability;
  }
}

export function isBackendUnreachableError(
  err: unknown,
): err is BackendTransportError {
  return (
    err instanceof BackendTransportError && err.reachability === "unreachable"
  );
}

export async function confirmBackendReachability(
  probe: (signal: AbortSignal) => Promise<boolean>,
  connection?: object,
): Promise<BackendReachability> {
  const track = isCurrentReachabilityConnection(connection);
  const startedAt = track ? ++revision : -1;
  const controller = new AbortController();
  const timer = globalThis.setTimeout(() => controller.abort(), 1500);
  try {
    const reachable = await probe(controller.signal);
    if (track && revision === startedAt && isCurrentReachabilityConnection(connection)) {
      if (reachable) noteBackendReachable(connection);
      else noteBackendUnreachable(connection);
    }
    return reachable ? "reachable" : "unreachable";
  } catch {
    if (track && revision === startedAt && isCurrentReachabilityConnection(connection)) {
      noteBackendUnreachable(connection);
    }
    return "unreachable";
  } finally {
    globalThis.clearTimeout(timer);
  }
}
