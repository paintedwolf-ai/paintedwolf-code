import { afterEach, describe, expect, it, vi } from "vitest";
import {
  cancelBackendStart,
  clearBackendConnection,
  discoverBackend,
  getBackendConnection,
  resetCredentialVault,
  restartBackend,
  setBackendConnection,
} from "./backend.ts";

const invokeMock = vi.fn();

vi.mock("@tauri-apps/api/core", () => ({
  invoke: (...args: unknown[]) => invokeMock(...args),
}));

vi.mock("../runtime.ts", () => ({
  isTauriRuntime: () => true,
  waitForTauriRuntime: async () => true,
}));

vi.mock("../windows/window-channel.ts", () => ({
  listenHostEvent: async () => () => {},
}));

afterEach(() => {
  clearBackendConnection();
  invokeMock.mockReset();
  vi.unstubAllEnvs();
  vi.unstubAllGlobals();
});

describe("discoverBackend", () => {
  it("maps start_sidecar invoke to baseUrl and apiToken", async () => {
    invokeMock.mockResolvedValueOnce({ port: 9123, api_token: "tok-abc" });
    const conn = await discoverBackend();
    expect(invokeMock).toHaveBeenCalledWith("start_sidecar");
    expect(conn).toEqual({
      baseUrl: "http://127.0.0.1:9123",
      apiToken: "tok-abc",
    });
  });

  it("falls back to attach_existing_daemon when start_sidecar fails", async () => {
    invokeMock
      .mockRejectedValueOnce(new Error("spawn failed"))
      .mockResolvedValueOnce({ port: 8787, api_token: "attach-tok" });
    const conn = await discoverBackend();
    expect(invokeMock).toHaveBeenNthCalledWith(1, "start_sidecar");
    expect(invokeMock).toHaveBeenNthCalledWith(2, "attach_existing_daemon");
    expect(conn.apiToken).toBe("attach-tok");
  });

  it("falls back to VITE dev token when tauri invoke paths fail", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue({
        ok: true,
        json: async () => ({
          status: "ok",
          version: "0.1.0",
          store_revision: 0,
          schema_version: 1,
        }),
      }),
    );
    invokeMock
      .mockRejectedValueOnce(new Error("spawn failed"))
      .mockResolvedValueOnce(null);
    vi.stubEnv("DEV", true);
    vi.stubEnv("VITE_LYCAON_API_TOKEN", "dev-token");
    vi.stubEnv("VITE_LYCAON_API_URL", "http://127.0.0.1:8787");
    const conn = await discoverBackend();
    expect(conn).toEqual({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "dev-token",
    });
  });
});

describe("restartBackend", () => {
  it("clears cache and invokes restart_sidecar", async () => {
    invokeMock.mockResolvedValueOnce({ port: 4000, api_token: "new-tok" });
    const conn = await restartBackend();
    expect(invokeMock).toHaveBeenCalledWith("restart_sidecar");
    expect(conn.apiToken).toBe("new-tok");
    expect(getBackendConnection()?.apiToken).toBe("new-tok");
  });

  it("does not overwrite a newer connection when an earlier restartBackend settles late", async () => {
    let resolveFirst: ((info: { port: number; api_token: string; generation: number }) => void) | undefined;
    invokeMock.mockImplementationOnce(() => new Promise((resolve) => { resolveFirst = resolve; }));

    const first = restartBackend();
    await vi.waitFor(() => expect(resolveFirst).toBeTypeOf("function"));
    setBackendConnection({ baseUrl: "http://127.0.0.1:4002", apiToken: "newer-tok" });

    resolveFirst!({ port: 4001, api_token: "stale-tok", generation: 1 });
    await first;
    expect(getBackendConnection()).toEqual({
      baseUrl: "http://127.0.0.1:4002",
      apiToken: "newer-tok",
    });
  });

  it("keeps the latest restartBackend token when two restarts settle out of order", async () => {
    let resolveFirst: ((info: { port: number; api_token: string; generation: number }) => void) | undefined;
    let resolveSecond: ((info: { port: number; api_token: string; generation: number }) => void) | undefined;
    invokeMock
      .mockImplementationOnce(() => new Promise((resolve) => { resolveFirst = resolve; }))
      .mockImplementationOnce(() => new Promise((resolve) => { resolveSecond = resolve; }));

    const first = restartBackend();
    await vi.waitFor(() => expect(resolveFirst).toBeTypeOf("function"));
    const second = restartBackend();
    await vi.waitFor(() => expect(resolveSecond).toBeTypeOf("function"));

    resolveSecond!({ port: 4012, api_token: "second-tok", generation: 2 });
    await second;
    expect(getBackendConnection()?.apiToken).toBe("second-tok");

    resolveFirst!({ port: 4011, api_token: "first-tok", generation: 1 });
    await first;
    expect(getBackendConnection()?.apiToken).toBe("second-tok");
  });
});

describe("cancelBackendStart", () => {
  it("requests cancellation through the managed lifecycle command", async () => {
    invokeMock.mockResolvedValueOnce(true);
    await expect(cancelBackendStart()).resolves.toBe(true);
    expect(invokeMock).toHaveBeenCalledWith("cancel_sidecar_start");
  });
});

describe("resetCredentialVault", () => {
  it("invokes the narrow desktop reset command", async () => {
    invokeMock.mockResolvedValueOnce(undefined);
    await resetCredentialVault();
    expect(invokeMock).toHaveBeenCalledWith("reset_credential_vault");
  });
});
