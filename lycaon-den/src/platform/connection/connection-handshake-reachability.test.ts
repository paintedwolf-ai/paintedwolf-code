import { afterEach, describe, expect, it, vi } from "vitest";
import {
  bindFixtureServices,
  closeMock,
  createFixtureApp,
  createLycaonClient,
  fetchHealth,
  installConnectionFixtureCleanup,
  lastSubscribeOptions,
  loadModule,
  reconcileActiveScope,
  refreshPreflight,
  subscribeEvents,
} from "./app-connection-test-fixture.ts";
import { reconnectDelayMs } from "../../api/events.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { testHostInfo } from "./host-identity-test.ts";
import { hostIdentity, incompatibleHost } from "./host-identity.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { createProjectsStore } from "../../store/projects-store.ts";
import { lycaonFetch, lycaonJson } from "../../api/http.ts";
import { confirmBackendReachability } from "./request-connectivity.ts";

installConnectionFixtureCleanup();

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe("connection handshake gating, cached reconnect, and generation-scoped reachability", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("defers attachKnownBackend readiness and subscription until handshake resolves, blocking incompatible and rejected hosts", async () => {
    const mod = await loadModule();
    const appStore = createFixtureApp();
    const shell = createShellStore("connected");
    shell.commitStageScope({ projectId: "p1", sessionId: "s1" });
    bindFixtureServices(mod, { shell });

    const hsIncompat = deferred<ReturnType<typeof testHostInfo>>();
    createLycaonClient.mockReturnValueOnce(stubClient({ getHost: () => hsIncompat.promise }));
    const incompatClient = mod.attachKnownBackend(appStore, { baseUrl: "http://127.0.0.1:8788", apiToken: "tok" });
    const incompatReady = mod.waitForKnownBackendHandshake(incompatClient);

    expect(appStore.state.sidecarStatus).toBe("connecting");
    expect(refreshPreflight).not.toHaveBeenCalled();
    expect(subscribeEvents).not.toHaveBeenCalled();

    hsIncompat.resolve(testHostInfo({ contract_version: "99.0.0" }));
    expect(await incompatReady).toBe(false);
    expect(appStore.state.sidecarStatus).toBe("connected");
    expect(incompatibleHost()?.contract_version).toBe("99.0.0");
    expect(refreshPreflight).not.toHaveBeenCalled();
    expect(subscribeEvents).not.toHaveBeenCalled();

    // Rejected handshake clears client and returns disconnected without readiness/subscription.
    const hsFail = deferred<ReturnType<typeof testHostInfo>>();
    createLycaonClient.mockReturnValueOnce(stubClient({ getHost: () => hsFail.promise }));
    const failClient = mod.attachKnownBackend(appStore, { baseUrl: "http://127.0.0.1:8789", apiToken: "tok2" });
    const failReady = mod.waitForKnownBackendHandshake(failClient);
    hsFail.reject(new Error("handshake refused"));
    expect(await failReady).toBe(false);
    expect(appStore.state.sidecarStatus).toBe("disconnected");
    expect(mod.getLycaonClient()).toBeNull();
    expect(refreshPreflight).not.toHaveBeenCalled();
    expect(subscribeEvents).not.toHaveBeenCalled();

    // Compatible control marks connected, runs readiness, and subscribes foreground project.
    const hsOk = deferred<ReturnType<typeof testHostInfo>>();
    createLycaonClient.mockReturnValueOnce(stubClient({ getHost: () => hsOk.promise }));
    const okClient = mod.attachKnownBackend(appStore, { baseUrl: "http://127.0.0.1:8790", apiToken: "tok3" });
    const okReady = mod.waitForKnownBackendHandshake(okClient);
    hsOk.resolve(testHostInfo({ host_id: "host-ok", boot_id: "boot-ok", contract_version: "1.0.0" }));
    expect(await okReady).toBe(true);
    expect(appStore.state.sidecarStatus).toBe("connected");
    expect(refreshPreflight).toHaveBeenCalledTimes(1);
    expect(subscribeEvents).toHaveBeenCalledTimes(1);
    expect(hostIdentity()?.host_id).toBe("host-ok");
  });

  it("does not fire readiness on incompatible cached reconnect and reconciles on boot_id change at a stable endpoint", async () => {
    const mod = await loadModule();
    const appStore = createFixtureApp();
    appStore.actions.setCurrentSession({ id: "sess-1" } as never);
    const shell = createShellStore("connected");
    shell.commitStageScope({ projectId: "p1", sessionId: "sess-1" });
    bindFixtureServices(mod, { shell });
    const projects = createProjectsStore(mod.getLycaonClient, { onProjectEvent: () => () => {} });
    bindFixtureServices(mod, { projects });

    let hostReply = testHostInfo({ host_id: "host-stable", boot_id: "boot-1", contract_version: "1.0.0" });
    createLycaonClient.mockReturnValueOnce(stubClient({
      getHost: vi.fn(async () => hostReply),
      listProjects: vi.fn(async () => []),
    }));
    await mod.connectAppBackend(appStore);
    refreshPreflight.mockClear();
    subscribeEvents.mockClear();
    reconcileActiveScope.mockClear();

    // Reconnecting with the same host_id and boot_id does not trigger reconciliation.
    await mod.connectAppBackend(appStore);
    expect(reconcileActiveScope).not.toHaveBeenCalled();
    refreshPreflight.mockClear();
    subscribeEvents.mockClear();

    // Restart on the same endpoint with a new boot_id (same host_id, same store_revision).
    hostReply = testHostInfo({ host_id: "host-stable", boot_id: "boot-2", contract_version: "1.0.0" });
    await mod.connectAppBackend(appStore);
    expect(reconcileActiveScope).toHaveBeenCalledTimes(1);
    expect(subscribeEvents).toHaveBeenCalledTimes(1);

    // Incompatible cached host does not run readiness or subscription.
    refreshPreflight.mockClear();
    subscribeEvents.mockClear();
    appStore.actions.setSidecarStatus("disconnected");
    hostReply = testHostInfo({ host_id: "host-stable", boot_id: "boot-3", contract_version: "99.0.0" });
    await mod.connectAppBackend(appStore);
    expect(appStore.state.sidecarStatus).toBe("connected");
    expect(refreshPreflight).not.toHaveBeenCalled();
    expect(subscribeEvents).not.toHaveBeenCalled();
  });

  it("ignores stale HTTP failure, body error, and late success across reused endpoint generations while preserving within-generation probe order", async () => {
    const mod = await loadModule();
    const appStore = createFixtureApp();
    bindFixtureServices(mod, {});

    const fetchFailA = deferred<Response>();
    const fetchBodyA = deferred<Response>();
    const fetchOkA = deferred<Response>();
    const sameEndpoint = "http://127.0.0.1:9010";
    vi.stubGlobal("fetch", vi.fn((url: string) => {
      if (url.endsWith("/v1/projects")) return fetchFailA.promise;
      if (url.endsWith("/v1/providers")) return fetchBodyA.promise;
      if (url.endsWith("/v1/host")) return fetchOkA.promise;
      if (url.endsWith("/health")) return Promise.reject(new TypeError("ECONNREFUSED"));
      return Promise.resolve(new Response(JSON.stringify({}), { status: 200 }));
    }));

    // Bind real clients with distinct connection lifetimes on the SAME endpoint URL.
    let boundConnA!: { baseUrl: string; apiToken: string };
    let boundConnB!: { baseUrl: string; apiToken: string };
    createLycaonClient
      .mockImplementationOnce((conn) => { boundConnA = conn; return stubClient({ getHost: async () => testHostInfo({ boot_id: "boot-a" }) }); })
      .mockImplementationOnce((conn) => { boundConnB = conn; return stubClient({ getHost: async () => testHostInfo({ boot_id: "boot-b" }) }); });

    const clientA = mod.attachKnownBackend(appStore, { baseUrl: sameEndpoint, apiToken: "tok-a" });
    await mod.waitForKnownBackendHandshake(clientA);
    const reqFailA = lycaonFetch(boundConnA, "/v1/projects");
    const reqBodyA = lycaonJson(boundConnA, "/v1/providers");
    const reqOkA = lycaonFetch(boundConnA, "/v1/host");

    const clientB = mod.attachKnownBackend(appStore, { baseUrl: sameEndpoint, apiToken: "tok-b" });
    await mod.waitForKnownBackendHandshake(clientB);
    expect(appStore.state.sidecarStatus).toBe("connected");

    // Stale A network failure must not mark B disconnected.
    fetchFailA.reject(new TypeError("connection reset"));
    await expect(reqFailA).rejects.toThrow();
    expect(appStore.state.sidecarStatus).toBe("connected");

    // Stale A body read TypeError must not mark B disconnected.
    fetchBodyA.resolve({
      ok: true,
      status: 200,
      json: async () => { throw new TypeError("body stream aborted"); },
    } as unknown as Response);
    await expect(reqBodyA).rejects.toThrow();
    expect(appStore.state.sidecarStatus).toBe("connected");

    // Stale A late success must not flip an offline B back to connected.
    appStore.actions.setSidecarStatus("disconnected");
    fetchOkA.resolve(new Response("{}", { status: 200 }));
    await reqOkA;
    expect(appStore.state.sidecarStatus).toBe("disconnected");

    // Within B, a newer reachability probe supersedes an older in-flight probe.
    const olderProbe = deferred<boolean>();
    const newerProbe = deferred<boolean>();
    const pOld = confirmBackendReachability(() => olderProbe.promise, boundConnB);
    const pNew = confirmBackendReachability(() => newerProbe.promise, boundConnB);
    newerProbe.resolve(true);
    await pNew;
    expect(appStore.state.sidecarStatus).toBe("connected");
    olderProbe.resolve(false);
    await pOld;
    expect(appStore.state.sidecarStatus).toBe("connected");
  });

  it("verifies handshake compatibility before reconnect or event-reconcile starts project or preflight work", async () => {
    const mod = await loadModule();
    const appStore = createFixtureApp();
    const shell = createShellStore("connected");
    shell.commitStageScope({ projectId: "p1", sessionId: "s1" });
    bindFixtureServices(mod, { shell });
    const projects = createProjectsStore(mod.getLycaonClient, { onProjectEvent: () => () => {} });
    bindFixtureServices(mod, { projects });

    let nextHost = () => Promise.resolve(testHostInfo({ host_id: "host-1", boot_id: "boot-1", contract_version: "1.0.0" }));
    const listProjects = vi.fn(async () => []);
    const getAgentPresence = vi.fn(async () => ({ project_id: "p1", revision: 1, entries: [] }));
    createLycaonClient.mockReturnValueOnce(stubClient({
      getHost: () => nextHost(),
      listProjects,
      getAgentPresence,
    }));
    await mod.connectAppBackend(appStore);
    listProjects.mockClear();
    getAgentPresence.mockClear();
    refreshPreflight.mockClear();
    closeMock.mockClear();

    // 1) onOpen("reconnect") holds preflight/presence/connected until handshake resolves; incompatible host stays quiet.
    const reconnectHs = deferred<ReturnType<typeof testHostInfo>>();
    nextHost = () => reconnectHs.promise;
    appStore.actions.setSidecarStatus("disconnected");
    lastSubscribeOptions?.onOpen?.("reconnect");
    await new Promise<void>((resolve) => setImmediate(resolve));
    expect(listProjects).not.toHaveBeenCalled();
    expect(getAgentPresence).not.toHaveBeenCalled();
    expect(refreshPreflight).not.toHaveBeenCalled();
    expect(appStore.state.sidecarStatus).toBe("disconnected");

    reconnectHs.resolve(testHostInfo({ host_id: "host-1", boot_id: "boot-2", contract_version: "99.0.0" }));
    await vi.waitFor(() => expect(incompatibleHost()?.contract_version).toBe("99.0.0"));
    expect(listProjects).not.toHaveBeenCalled();
    expect(getAgentPresence).not.toHaveBeenCalled();
    expect(refreshPreflight).not.toHaveBeenCalled();
    expect(closeMock).toHaveBeenCalled();

    // 2) Compatible control: reconnect verifies handshake first, then refreshes preflight and presence once.
    const okHs = deferred<ReturnType<typeof testHostInfo>>();
    nextHost = () => Promise.resolve(testHostInfo({ host_id: "host-1", boot_id: "boot-3", contract_version: "1.0.0" }));
    createLycaonClient.mockReturnValueOnce(stubClient({
      getHost: () => nextHost(),
      listProjects,
      getAgentPresence,
    }));
    await mod.connectAppBackend(appStore);
    listProjects.mockClear();
    getAgentPresence.mockClear();
    refreshPreflight.mockClear();
    appStore.actions.setSidecarStatus("disconnected");
    nextHost = () => okHs.promise;

    lastSubscribeOptions?.onOpen?.("reconnect");
    await new Promise<void>((resolve) => setImmediate(resolve));
    expect(refreshPreflight).not.toHaveBeenCalled();
    expect(getAgentPresence).not.toHaveBeenCalled();

    okHs.resolve(testHostInfo({ host_id: "host-1", boot_id: "boot-3", contract_version: "1.0.0" }));
    await vi.waitFor(() => expect(refreshPreflight).toHaveBeenCalledTimes(1));
    expect(getAgentPresence).toHaveBeenCalledTimes(1);
    expect(appStore.state.sidecarStatus).toBe("connected");

    // 3) onReconcile also verifies handshake before requesting projects or presence.
    listProjects.mockClear();
    getAgentPresence.mockClear();
    const reconcileHs = deferred<ReturnType<typeof testHostInfo>>();
    nextHost = () => reconcileHs.promise;
    const reconciling = lastSubscribeOptions!.onReconcile!();
    await new Promise<void>((resolve) => setImmediate(resolve));
    expect(listProjects).not.toHaveBeenCalled();
    expect(getAgentPresence).not.toHaveBeenCalled();

    reconcileHs.resolve(testHostInfo({ host_id: "host-1", boot_id: "boot-4", contract_version: "99.0.0" }));
    await reconciling;
    expect(listProjects).not.toHaveBeenCalled();
    expect(getAgentPresence).not.toHaveBeenCalled();
  });

  it("covers gateway failure from old connection, headers during pending handshake, same connection object bound twice, late handshake identity, unchanged boot_id, and stale probe failure while newer probe is active", async () => {
    const mod = await loadModule();
    const appStore = createFixtureApp();
    appStore.actions.setCurrentSession({ id: "sess-1" } as never);
    bindFixtureServices(mod, {});

    // Same connection object bound twice produces distinct connection identities.
    const sharedConnection = { baseUrl: "http://127.0.0.1:9020", apiToken: "shared-tok" };
    const hs1 = deferred<ReturnType<typeof testHostInfo>>();
    const hs2 = deferred<ReturnType<typeof testHostInfo>>();
    let bound1!: { baseUrl: string; apiToken: string };
    let bound2!: { baseUrl: string; apiToken: string };
    createLycaonClient
      .mockImplementationOnce((conn) => { bound1 = conn; return stubClient({ getHost: () => hs1.promise }); })
      .mockImplementationOnce((conn) => { bound2 = conn; return stubClient({ getHost: () => hs2.promise }); });

    const c1 = mod.attachKnownBackend(appStore, sharedConnection);
    const c1Ready = mod.waitForKnownBackendHandshake(c1);

    let healthOk = true;
    // Response headers arriving during a pending handshake must not mark connected or fire preflight.
    vi.stubGlobal("fetch", vi.fn((url: string) => {
      if (url.endsWith("/v1/projects")) return Promise.resolve(new Response("bad gateway", { status: 502 }));
      if (url.endsWith("/health")) return Promise.resolve(new Response(JSON.stringify({ status: "ok" }), { status: healthOk ? 200 : 503 }));
      return Promise.resolve(new Response("{}", { status: 200 }));
    }));
    await lycaonFetch(bound1, "/v1/providers");
    expect(appStore.state.sidecarStatus).toBe("connecting");
    expect(refreshPreflight).not.toHaveBeenCalled();

    // Bind the same connection object a second time -> cloned into a distinct reference.
    const c2 = mod.attachKnownBackend(appStore, sharedConnection);
    const c2Ready = mod.waitForKnownBackendHandshake(c2);
    expect(bound1).not.toBe(bound2);

    // Resolve c2 first, then resolve c1 late -> hostIdentity stays c2's identity.
    hs2.resolve(testHostInfo({ host_id: "host-2", boot_id: "boot-2", contract_version: "1.0.0" }));
    expect(await c2Ready).toBe(true);
    expect(hostIdentity()?.host_id).toBe("host-2");
    expect(hostIdentity()?.boot_id).toBe("boot-2");

    hs1.resolve(testHostInfo({ host_id: "host-1", boot_id: "boot-1", contract_version: "1.0.0" }));
    expect(await c1Ready).toBe(false);
    expect(hostIdentity()?.host_id).toBe("host-2");
    expect(hostIdentity()?.boot_id).toBe("boot-2");

    // Gateway failure (HTTP 502) from old connection bound1 must not mark bound2 disconnected.
    const res502 = await lycaonFetch(bound1, "/v1/projects");
    expect(res502.status).toBe(502);
    expect(appStore.state.sidecarStatus).toBe("connected");

    // Nor when the old connection's health check fails too: only its own request does.
    healthOk = false;
    await expect(lycaonFetch(bound1, "/v1/projects")).rejects.toMatchObject({ reachability: "unreachable", responseStatus: 502 });
    expect(appStore.state.sidecarStatus).toBe("connected");
    healthOk = true;

    // Stale reachability probe failure arriving while a newer probe is still active must not disconnect.
    const staleProbe = deferred<boolean>();
    const activeProbe = deferred<boolean>();
    const pStale = confirmBackendReachability(() => staleProbe.promise, bound2);
    const pActive = confirmBackendReachability(() => activeProbe.promise, bound2);
    staleProbe.resolve(false);
    await pStale;
    expect(appStore.state.sidecarStatus).toBe("connected");
    activeProbe.resolve(true);
    await pActive;
    expect(appStore.state.sidecarStatus).toBe("connected");

    // Unchanged boot_id + host_id + store_revision on cached connect causes no reconciliation.
    reconcileActiveScope.mockClear();
    createLycaonClient.mockReturnValueOnce(stubClient({
      getHost: vi.fn(async () => testHostInfo({ host_id: "host-2", boot_id: "boot-2", contract_version: "1.0.0" })),
      listProjects: vi.fn(async () => []),
    }));
    const unchanged = mod.attachKnownBackend(appStore, { baseUrl: "http://127.0.0.1:9021", apiToken: "tok-same" });
    await mod.waitForKnownBackendHandshake(unchanged);
    reconcileActiveScope.mockClear();
    await mod.connectAppBackend(appStore);
    expect(reconcileActiveScope).not.toHaveBeenCalled();
  });

  it("retries reconnect check with reconnect delays after a failed health request and refreshes everything once when the host responds", async () => {
    const mod = await loadModule();
    const appStore = createFixtureApp();
    const shell = createShellStore("connected");
    shell.commitStageScope({ projectId: "p1", sessionId: "s1" });
    bindFixtureServices(mod, { shell });
    const projects = createProjectsStore(mod.getLycaonClient, { onProjectEvent: () => () => {} });
    bindFixtureServices(mod, { projects });

    const getAgentPresence = vi.fn(async () => ({ project_id: "p1", revision: 1, entries: [] }));
    const getHost = vi.fn(async () => testHostInfo({ host_id: "host-retry", boot_id: "boot-1", contract_version: "1.0.0" }));
    createLycaonClient.mockReturnValueOnce(stubClient({
      getHost,
      listProjects: vi.fn(async () => []),
      getAgentPresence,
    }));
    await mod.connectAppBackend(appStore);

    vi.useFakeTimers();
    try {
      getAgentPresence.mockClear();
      refreshPreflight.mockClear();
      getHost.mockClear();
      fetchHealth.mockClear();
      fetchHealth
        .mockRejectedValueOnce(new Error("transient health timeout"))
        .mockResolvedValueOnce({ status: "ok", store_revision: 1 });
      appStore.actions.setSidecarStatus("disconnected");

      lastSubscribeOptions?.onOpen?.("reconnect");
      await vi.advanceTimersByTimeAsync(0);
      expect(fetchHealth).toHaveBeenCalledTimes(1);
      expect(getHost).not.toHaveBeenCalled();
      expect(refreshPreflight).not.toHaveBeenCalled();
      expect(getAgentPresence).not.toHaveBeenCalled();
      expect(appStore.state.sidecarStatus).toBe("disconnected");

      await vi.advanceTimersByTimeAsync(reconnectDelayMs(1));
      expect(fetchHealth).toHaveBeenCalledTimes(2);
      expect(getHost).toHaveBeenCalledTimes(1);
      expect(refreshPreflight).toHaveBeenCalledTimes(1);
      expect(getAgentPresence).toHaveBeenCalledTimes(1);
      expect(appStore.state.sidecarStatus).toBe("connected");

      await vi.advanceTimersByTimeAsync(reconnectDelayMs(2));
      expect(fetchHealth).toHaveBeenCalledTimes(2);
      expect(refreshPreflight).toHaveBeenCalledTimes(1);
      expect(getAgentPresence).toHaveBeenCalledTimes(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("still runs reconnect open refresh when the host is compatible but the subsequent reload throws", async () => {
    const mod = await loadModule();
    const appStore = createFixtureApp();
    appStore.actions.setCurrentSession({ id: "sess-reload-throw" } as never);
    const shell = createShellStore("connected");
    shell.commitStageScope({ projectId: "p1", sessionId: "sess-reload-throw" });
    bindFixtureServices(mod, { shell });
    const projects = createProjectsStore(mod.getLycaonClient, { onProjectEvent: () => () => {} });
    bindFixtureServices(mod, { projects });

    const getAgentPresence = vi.fn(async () => ({ project_id: "p1", revision: 1, entries: [] }));
    createLycaonClient.mockReturnValueOnce(stubClient({
      getHost: vi.fn(async () => testHostInfo({ host_id: "host-reload", boot_id: "boot-1", contract_version: "1.0.0" })),
      listProjects: vi.fn(async () => []),
      getAgentPresence,
    }));
    await mod.connectAppBackend(appStore);

    getAgentPresence.mockClear();
    refreshPreflight.mockClear();
    reconcileActiveScope.mockImplementationOnce(() => {
      throw new Error("reload failed after compatible handshake");
    });
    appStore.actions.setSidecarStatus("disconnected");

    lastSubscribeOptions?.onOpen?.("reconnect");
    await vi.waitFor(() => expect(refreshPreflight).toHaveBeenCalledTimes(1));
    expect(getAgentPresence).toHaveBeenCalledTimes(1);
    expect(appStore.state.sidecarStatus).toBe("connected");
  });
});
