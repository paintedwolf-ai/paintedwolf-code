import { createSignal } from "solid-js";
import { OperationScope } from "../../shared/latest-operation.ts";
import type { LycaonClient } from "../../api/client.ts";
import { createLycaonClient } from "../../api/client-impl.ts";
import { noteContinuationHostBoot } from "../../notices/continuation-notices.ts";
import type { BackendConnection } from "./backend.ts";
import { contractCompatible, noteHostInfo, type HostInfoNote } from "./host-identity.ts";
import { setActiveReachabilityConnection } from "./request-connectivity.ts";

export class ConnectionHost {
  // Reactive so views that read the client before connecting re-run once it binds.
  private readonly clientSignal = createSignal<LycaonClient | null>(null);
  private clientValue: LycaonClient | null = null;
  private currentConnection: BackendConnection | null = null;
  private readonly scope = new OperationScope();
  private currentGeneration = 0;
  private handshakePending = false;
  private get currentClient(): LycaonClient | null {
    // Handshakes read the bound client immediately; views follow its publication.
    void this.clientSignal[0]();
    return this.clientValue;
  }
  private set currentClient(client: LycaonClient | null) {
    this.clientValue = client;
    this.clientSignal[1](() => client);
  }
  get client(): LycaonClient | null { return this.currentClient; }
  get connection(): BackendConnection | null { return this.currentConnection; }
  get generation(): number { return this.currentGeneration; }
  get handshakeInFlight(): boolean { return this.handshakePending; }
  advance(): void {
    this.scope.invalidate();
    this.currentGeneration++;
    this.handshakePending = false;
    setActiveReachabilityConnection(null);
  }
  bind(connection: BackendConnection): LycaonClient {
    const boundConnection: BackendConnection = { ...connection };
    this.currentConnection = boundConnection;
    setActiveReachabilityConnection(boundConnection);
    this.currentClient = createLycaonClient(boundConnection);
    return this.currentClient;
  }
  clear(): void {
    this.scope.invalidate();
    this.currentGeneration++;
    this.currentClient = null;
    this.currentConnection = null;
    this.handshakePending = false;
    setActiveReachabilityConnection(null);
  }
  readonly setClientForTest = (client: LycaonClient | null): void => { this.currentClient = client; };
  readonly getClient = (): LycaonClient | null => this.currentClient;
  assertCurrent(generation: number, client?: LycaonClient): void {
    if (generation !== this.currentGeneration || (client && this.currentClient !== client)) {
      throw new DOMException("Backend connection changed.", "AbortError");
    }
  }
  async handshake(client: LycaonClient, generation: number): Promise<HostInfoNote> {
    const token = this.scope.capture();
    this.handshakePending = true;
    try {
      const info = await client.getHost();
      if (!token.isCurrent()) {
        throw new DOMException("Backend connection changed.", "AbortError");
      }
      this.assertCurrent(generation, client);
      if (contractCompatible(info.contract_version)) noteContinuationHostBoot(info.host_id, info.boot_id);
      return noteHostInfo(info);
    } finally {
      if (token.finish() && generation === this.currentGeneration) this.handshakePending = false;
    }
  }
}
