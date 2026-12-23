// Requests a panel keeps while a metadata refresh replaces its rows. Each
// belongs to one client and one key, so another recipient never sees it.
export class PendingRequests<T> {
  private readonly clients = new WeakMap<object, Map<string, T>>();

  for(client: object) {
    let requests = this.clients.get(client);
    if (!requests) {
      requests = new Map();
      this.clients.set(client, requests);
    }
    return requests;
  }
}
