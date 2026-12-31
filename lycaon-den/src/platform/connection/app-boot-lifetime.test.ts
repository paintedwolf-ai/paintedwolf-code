// @vitest-environment jsdom
import { expect, it, vi } from "vitest";
import { connectionServicesFixture } from "../../test/connection-services-fixture.ts";
import {
  installConnectionFixtureCleanup,
  loadModule,
  createLycaonClient,
  discoverBackend,
  readSidecarInfo,
  subscribeEvents,
} from "./app-connection-test-fixture.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { createProjectsStore } from "../../store/projects-store.ts";
import { projectToCached } from "../../store/boot-cache-model.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { testHostInfo } from "./host-identity-test.ts";
import { incompatibleHost } from "./host-identity.ts";

vi.mock("../../store/app-state-snapshot.ts", async (original) => ({
  ...await original<typeof import("../../store/app-state-snapshot.ts")>(),
  loadSharedAppState: vi.fn().mockResolvedValue({ version: 1, recents: [] }),
  getAppStateSnapshot: vi.fn().mockReturnValue({ version: 1, recents: [] }),
}));
vi.mock("./boot-fallback.ts", () => ({ dismissBootFallback: vi.fn() }));
vi.mock("../../files/documents/files-hot-exit-window.ts", () => ({ watchWindowExitForHotExit: vi.fn() }));
vi.mock("../../files/tree/files-tree-view-window.ts", () => ({ watchWindowExitForFilesTreeView: vi.fn() }));
vi.mock("../persistence/app-state-window.ts", () => ({ watchWindowExitForAppState: vi.fn() }));

installConnectionFixtureCleanup();

it("cannot start connection work when the binding retires during boot state loading", async () => {
  const mod = await loadModule();
  const { loadSharedAppState } = await import("../../store/app-state-snapshot.ts");
  const { startAppBoot } = await import("./app-boot.ts");
  const { appBootPreparation } = await import("./app-boot-readiness.ts");
  const { watchEngineState } = await import("./engine-supervision.ts");
  vi.mocked(watchEngineState).mockClear();
  let resolve!: (state: never) => void;
  vi.mocked(loadSharedAppState).mockReturnValueOnce(new Promise(done => { resolve = done; }));
  const services = connectionServicesFixture();
  const binding = mod.bindAppConnection(services);
  const boot = startAppBoot({
    appStore: services.app, projects: services.projects, recents: services.recents, shell: services.shell,
  }, binding.signal);
  binding.dispose();
  expect(binding.signal.aborted).toBe(true);
  expect(appBootPreparation.ready()).toBe(true);
  resolve({ version: 1, recents: [] } as never);
  await boot;
  expect(discoverBackend).not.toHaveBeenCalled();
  expect(subscribeEvents).not.toHaveBeenCalled();
  expect(watchEngineState).not.toHaveBeenCalled();
  expect(mod.getLycaonClient()).toBeNull();
  expect(mod.getRegisteredNoticeStore()).toBeNull();
});

it("stops a late engine follower when boot is canceled during registration", async () => {
  const mod = await loadModule();
  const { startAppBoot } = await import("./app-boot.ts");
  const { watchEngineState } = await import("./engine-supervision.ts");
  const services = connectionServicesFixture();
  const binding = mod.bindAppConnection(services);
  const controller = new AbortController();
  let finish!: (stop: () => void) => void;
  vi.mocked(watchEngineState).mockImplementationOnce(() => new Promise(resolve => { finish = resolve; }));
  const boot = startAppBoot({ appStore: services.app, projects: services.projects, recents: services.recents, shell: services.shell }, controller.signal);
  await vi.waitFor(() => expect(finish).toBeTypeOf("function"));
  controller.abort();
  const stop = vi.fn(); finish(stop);
  await boot;
  expect(stop).toHaveBeenCalledOnce();
  expect(discoverBackend).not.toHaveBeenCalled();
  binding.dispose();
});

it("cannot publish connection or session work after retirement during discovery", async () => {
  const mod = await loadModule();
  const { startAppBoot } = await import("./app-boot.ts");
  const { appBootPreparation } = await import("./app-boot-readiness.ts");
  const services = connectionServicesFixture();
  const binding = mod.bindAppConnection(services);
  let finish!: (connection: { baseUrl: string; apiToken: string }) => void;
  discoverBackend.mockImplementationOnce(() => new Promise(resolve => { finish = resolve; }));
  await startAppBoot({ appStore: services.app, projects: services.projects, recents: services.recents, shell: services.shell }, binding.signal);
  await vi.waitFor(() => expect(discoverBackend).toHaveBeenCalledOnce());
  binding.dispose(); finish({ baseUrl: "http://test", apiToken: "test" });
  await vi.waitFor(() => expect(appBootPreparation.ready()).toBe(true));
  expect(subscribeEvents).not.toHaveBeenCalled();
  expect(services.shell.state.foreground).toBeNull();
  expect(mod.getLycaonClient()).toBeNull();
});


it("does not install boot resources for an already retired window", async () => {
  const { startAppBoot } = await import("./app-boot.ts");
  const { loadSharedAppState } = await import("../../store/app-state-snapshot.ts");
  const services = connectionServicesFixture(); const controller = new AbortController();
  controller.abort(); vi.mocked(loadSharedAppState).mockClear();
  await startAppBoot({ appStore: services.app, projects: services.projects, recents: services.recents, shell: services.shell }, controller.signal);
  expect(loadSharedAppState).not.toHaveBeenCalled();
  expect(discoverBackend).not.toHaveBeenCalled();
});

it("abandons restoration if retirement happens while recent sessions load", async () => {
  const mod = await loadModule();
  const { startAppBoot } = await import("./app-boot.ts");
  const services = connectionServicesFixture(); const binding = mod.bindAppConnection(services);
  let finish!: () => void;
  vi.spyOn(services.recents, "load").mockImplementationOnce(() => new Promise(resolve => { finish = resolve; }));
  const boot = startAppBoot({ appStore: services.app, projects: services.projects, recents: services.recents, shell: services.shell }, binding.signal);
  await vi.waitFor(() => expect(finish).toBeTypeOf("function"));
  binding.dispose(); finish(); await boot;
  expect(discoverBackend).not.toHaveBeenCalled();
  expect(services.shell.state.foreground).toBeNull();
});

it("does not request projects against a newer unverified host when attachOnly boot is superseded, while real offline attach mounts saved state", async () => {
  const mod = await loadModule();
  const { startAppBoot } = await import("./app-boot.ts");
  const { loadSharedAppState } = await import("../../store/app-state-snapshot.ts");
  const baseServices = connectionServicesFixture();
  const projects = createProjectsStore(mod.getLycaonClient, { onProjectEvent: () => () => {} });
  const services = { ...baseServices, projects };
  const binding = mod.bindAppConnection(services);

  // Superseded attach: host 1 handshake is pending when host 2 attaches with pending handshake.
  let rejectHost1!: (err: Error) => void;
  let resolveHost2!: (info: ReturnType<typeof testHostInfo>) => void;
  const listProjects1 = vi.fn(async () => []);
  const listProjects2 = vi.fn(async () => []);
  readSidecarInfo.mockResolvedValueOnce({ baseUrl: "http://127.0.0.1:9101", apiToken: "tok-1" });
  createLycaonClient
    .mockReturnValueOnce(stubClient({
      getHost: () => new Promise((_, reject) => { rejectHost1 = reject; }),
      listProjects: listProjects1,
    }))
    .mockReturnValueOnce(stubClient({
      getHost: () => new Promise((resolve) => { resolveHost2 = resolve; }),
      listProjects: listProjects2,
    }));

  const boot = startAppBoot({
    appStore: services.app,
    projects: services.projects,
    recents: services.recents,
    shell: services.shell,
    attachOnly: true,
  }, binding.signal);
  await vi.waitFor(() => expect(rejectHost1).toBeTypeOf("function"));

  const replacement = mod.attachKnownBackend(services.app, { baseUrl: "http://127.0.0.1:9102", apiToken: "tok-2" });
  const replacementReady = mod.waitForKnownBackendHandshake(replacement);
  rejectHost1(new Error("old host unreachable"));
  await boot;
  await new Promise<void>((resolve) => setImmediate(resolve));

  expect(listProjects1).not.toHaveBeenCalled();
  expect(listProjects2).not.toHaveBeenCalled();

  resolveHost2(testHostInfo({ host_id: "host-2", boot_id: "boot-2", contract_version: "1.0.0" }));
  expect(await replacementReady).toBe(true);
  await services.projects.hydrate();
  expect(listProjects2).toHaveBeenCalledTimes(1);

  // Control: real offline attach still mounts from saved state without calling listProjects.
  binding.dispose();
  const offlineBase = connectionServicesFixture();
  const offlineProjects = createProjectsStore(mod.getLycaonClient, { onProjectEvent: () => () => {} });
  const offlineServices = { ...offlineBase, projects: offlineProjects };
  const offlineBinding = mod.bindAppConnection(offlineServices);
  const { getAppStateSnapshot } = await import("../../store/app-state-snapshot.ts");
  const savedSnapshot = {
    version: 1,
    recents: [],
    cachedProjects: [projectToCached({ ...wireProject("/saved", "saved-p1"), name: "Saved" })],
  } as never;
  vi.mocked(getAppStateSnapshot).mockReturnValue(savedSnapshot);
  vi.mocked(loadSharedAppState).mockResolvedValueOnce(savedSnapshot);
  const offlineListProjects = vi.fn(async () => []);
  readSidecarInfo.mockResolvedValueOnce({ baseUrl: "http://127.0.0.1:9103", apiToken: "tok-offline" });
  createLycaonClient.mockReturnValueOnce(stubClient({
    getHost: vi.fn().mockRejectedValue(new Error("connection refused")),
    listProjects: offlineListProjects,
  }));

  try {
    await startAppBoot({
      appStore: offlineServices.app,
      projects: offlineServices.projects,
      recents: offlineServices.recents,
      shell: offlineServices.shell,
      attachOnly: true,
    }, offlineBinding.signal);
    await vi.waitFor(() => expect(offlineServices.app.state.sidecarStatus).toBe("disconnected"));
    expect(offlineListProjects).not.toHaveBeenCalled();
    expect(offlineServices.projects.byId("saved-p1")?.name).toBe("Saved");
  } finally {
    vi.mocked(getAppStateSnapshot).mockReturnValue({ version: 1, recents: [] } as never);
    offlineBinding.dispose();
  }
});

it("starts from saved offline state when an AbortError occurs while the boot attempt is still current", async () => {
  const mod = await loadModule();
  const { startAppBoot } = await import("./app-boot.ts");
  const { getAppStateSnapshot, loadSharedAppState } = await import("../../store/app-state-snapshot.ts");
  const baseServices = connectionServicesFixture();
  const projects = createProjectsStore(mod.getLycaonClient, { onProjectEvent: () => () => {} });
  const services = { ...baseServices, projects };
  const binding = mod.bindAppConnection(services);

  const savedSnapshot = {
    version: 1,
    recents: [],
    cachedProjects: [projectToCached({ ...wireProject("/saved-abort", "abort-saved-p1"), name: "Abort Saved" })],
  } as never;
  vi.mocked(getAppStateSnapshot).mockReturnValue(savedSnapshot);
  vi.mocked(loadSharedAppState).mockResolvedValueOnce(savedSnapshot);

  const abortErr = new Error("request timed out");
  abortErr.name = "AbortError";
  discoverBackend.mockRejectedValueOnce(abortErr);

  try {
    await startAppBoot({
      appStore: services.app,
      projects: services.projects,
      recents: services.recents,
      shell: services.shell,
    }, binding.signal);
    await vi.waitFor(() => {
      expect(discoverBackend).toHaveBeenCalledTimes(1);
      expect(services.projects.state.loaded).toBe(true);
    });
    expect(services.projects.byId("abort-saved-p1")?.name).toBe("Abort Saved");
  } finally {
    vi.mocked(getAppStateSnapshot).mockReturnValue({ version: 1, recents: [] } as never);
    binding.dispose();
  }
});

it("stops main-window boot without project or event requests when the host contract is incompatible", async () => {
  const mod = await loadModule();
  const { startAppBoot } = await import("./app-boot.ts");
  const services = connectionServicesFixture();
  const binding = mod.bindAppConnection(services);
  const listProjects = vi.fn(async () => []);
  discoverBackend.mockResolvedValueOnce({ baseUrl: "http://127.0.0.1:9104", apiToken: "tok-incompat" });
  createLycaonClient.mockReturnValueOnce(stubClient({
    getHost: vi.fn(async () => testHostInfo({ host_id: "host-old", contract_version: "99.0.0" })),
    listProjects,
  }));

  await startAppBoot({
    appStore: services.app,
    projects: services.projects,
    recents: services.recents,
    shell: services.shell,
  }, binding.signal);
  await vi.waitFor(() => expect(incompatibleHost()?.contract_version).toBe("99.0.0"));
  expect(listProjects).not.toHaveBeenCalled();
  expect(subscribeEvents).not.toHaveBeenCalled();
  binding.dispose();
});
