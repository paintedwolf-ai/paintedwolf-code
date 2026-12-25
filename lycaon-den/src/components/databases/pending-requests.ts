import { createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { clientHost } from "../../platform/connection/host-identity.ts";

/** Where one request stands. */
export type RequestProgress = {
  /**
   * Only `committing` can save anything. It is `unconfirmed` once its answer is
   * lost, and `checking` asks for it again.
   */
  state: "reviewing" | "reviewed" | "exporting" | "committing" | "unconfirmed" | "checking" | "ended";
  /** What the person is told about it. */
  message: string;
  /** What it does while it waits for its answer. */
  running?: string;
  /** The generation it saved. Only the host's receipt gives it. */
  generation?: number;
  /** The client whose answer it waits for. */
  sender: object;
};

/** A request with what it works on, which it lets go once it ends. */
export type RequestValue<W> = RequestProgress & { work: W | undefined };

const waiting: ReadonlySet<RequestProgress["state"]> = new Set(["reviewing", "exporting", "committing", "checking"]);
const open: ReadonlySet<RequestProgress["state"]> = new Set(["committing", "unconfirmed", "checking"]);

// Entries are current at once; the revision only tells the views.
type Revision = { read: () => number; changed: () => void };

/** One request. It changes and removes only its own entry, however late it ends. */
export class PendingRequest<W> {
  private readonly entries: Map<string, PendingRequest<W>>;
  private readonly key: string;
  private readonly revision: Revision;
  private kept: RequestValue<W>;

  constructor(entries: Map<string, PendingRequest<W>>, key: string, kept: RequestValue<W>, revision: Revision) {
    this.entries = entries;
    this.key = key;
    this.kept = kept;
    this.revision = revision;
  }

  get value(): RequestValue<W> {
    void this.revision.read();
    return this.kept;
  }

  /** Records progress. A request that ended keeps its result, unless a receipt proves that it saved something. */
  update(progress: Partial<RequestValue<W>>) {
    if (this.kept.state === "ended" && progress.generation === undefined) return;
    const next = { ...this.kept, ...progress };
    this.kept = next.state === "ended" ? { ...next, work: undefined } : next;
    this.revision.changed();
  }

  /** True while the answer to `client` is outstanding. A newer client can ask again. */
  waitsFor(client: object): boolean {
    return waiting.has(this.value.state) && this.value.sender === client;
  }

  /** True while the request may have saved something that nobody has confirmed. */
  get open(): boolean { return open.has(this.value.state); }

  remove() {
    if (this.entries.get(this.key) !== this) return;
    this.entries.delete(this.key);
    this.revision.changed();
  }
}

/** The requests of this window, one for each key, whichever view shows them. */
export class PendingRequests<W> {
  private readonly entries = new Map<string, PendingRequest<W>>();
  private readonly revision: Revision;

  constructor() {
    const [read, bump] = createSignal(0);
    this.revision = { read, changed: () => { bump((count) => count + 1); } };
  }

  at(key: string): PendingRequest<W> | undefined {
    void this.revision.read();
    return this.entries.get(key);
  }

  /** Starts a request, unless the one under the key is still open. The views show that one. */
  start(key: string, value: RequestValue<W>): PendingRequest<W> | undefined {
    if (this.entries.get(key)?.open) return undefined;
    const request = new PendingRequest(this.entries, key, value, this.revision);
    this.entries.set(key, request);
    this.revision.changed();
    return request;
  }

  /** Lets the request under the key go if it ended. */
  forgetEnded(key: string) {
    const request = this.entries.get(key);
    if (request?.value.state === "ended") request.remove();
  }
}

/**
 * Names a chat's database for one person on one host, across reconnects.
 * Undefined until the client's own handshake says which host answers it.
 */
export function requestKey(client: LycaonClient, projectId: string, sessionId: string, rootId: string): string | undefined {
  const host = clientHost(client);
  return host && JSON.stringify([host.host_id, host.caller.id, projectId, sessionId, rootId]);
}
