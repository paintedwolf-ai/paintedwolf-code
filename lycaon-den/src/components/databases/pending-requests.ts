/**
 * One operation that a panel keeps under a client and a key. It changes and
 * removes only its own entry, however late it ends.
 */
export class PendingRequest<T> {
  private readonly entries: Map<string, PendingRequest<T>>;
  private readonly key: string;
  private kept: T;

  constructor(entries: Map<string, PendingRequest<T>>, key: string, kept: T) {
    this.entries = entries;
    this.key = key;
    this.kept = kept;
  }

  get value(): T { return this.kept; }

  update(value: T) { this.kept = value; }

  end() {
    if (this.entries.get(this.key) === this) this.entries.delete(this.key);
  }
}

/**
 * Operations a panel keeps while a metadata refresh replaces its rows. Each
 * belongs to one client and one key, so another recipient never sees it.
 */
export class PendingRequests<T> {
  private readonly clients = new WeakMap<object, Map<string, PendingRequest<T>>>();

  /** Keeps a new operation. The one before it under the key must have ended. */
  start(client: object, key: string, value: T): PendingRequest<T> {
    let entries = this.clients.get(client);
    if (!entries) {
      entries = new Map();
      this.clients.set(client, entries);
    }
    if (entries.has(key)) throw new Error("An earlier request has not ended");
    const request = new PendingRequest(entries, key, value);
    entries.set(key, request);
    return request;
  }

  /** Hands the operation under a key to the row that replaced its first one. */
  resume(client: object, key: string): PendingRequest<T> | undefined {
    return this.clients.get(client)?.get(key);
  }
}
