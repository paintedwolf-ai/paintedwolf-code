import { createRoot } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import { APP_SCOPE, noticeScopeKey } from "../../notices/notice-scope.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import {
  createMountedGuard,
  createSettingsWriter,
  useSettingsErrorVisible,
} from "./settings-write-error.ts";

describe("createSettingsWriter", () => {
  afterEach(() => {
    registerNoticePublisher(null);
  });

  const appNotices = (store: ReturnType<typeof createNoticeStore>) =>
    store.index().get(noticeScopeKey(APP_SCOPE)) ?? [];

  it("throws when a mount guard is created outside a reactive owner", () => {
    expect(() => createMountedGuard()).toThrow();
    expect(() => useSettingsErrorVisible()).toThrow();
  });

  it("shows inline and emits no app notice when the surface is visible", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const showInline = vi.fn();

    await createRoot(async (dispose) => {
      const writer = createSettingsWriter({ showInline });
      await writer.run({
        setting: "Host resource access",
        write: () => Promise.reject(new Error("permission denied")),
      });
      dispose();
    });

    expect(showInline).toHaveBeenCalledTimes(1);
    expect(showInline).toHaveBeenCalledWith("permission denied", expect.any(Error), "write");
    expect(appNotices(notices)).toHaveLength(0);
  });

  it("keeps distinct notices when two different settings fail after the page closes, without folding punctuation", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const showInline = vi.fn();

    let rejectFirst!: (err: Error) => void;
    let rejectSecond!: (err: Error) => void;
    let p1!: Promise<unknown>;
    let p2!: Promise<unknown>;

    createRoot((dispose) => {
      const writer = createSettingsWriter({ showInline });
      p1 = writer.run({
        setting: "MCP provider (a.b)",
        write: () => new Promise((_, rej) => { rejectFirst = rej; }),
      });
      p2 = writer.run({
        setting: "MCP provider (a-b)",
        write: () => new Promise((_, rej) => { rejectSecond = rej; }),
      });
      dispose();
    });

    rejectFirst(new Error("first failed"));
    rejectSecond(new Error("second failed"));
    await Promise.all([p1, p2]);

    expect(showInline).not.toHaveBeenCalled();
    const published = appNotices(notices);
    expect(published).toHaveLength(2);
    expect(published).toMatchObject([
      {
        severity: "error",
        code: "settings_write_failed:MCP provider (a.b)",
        title: "Failed to save MCP provider (a.b)",
        message: "first failed",
      },
      {
        severity: "error",
        code: "settings_write_failed:MCP provider (a-b)",
        title: "Failed to save MCP provider (a-b)",
        message: "second failed",
      },
    ]);
  });

  it("reports unconfirmed save with detail on connection replacement or AbortError without explicit cancel", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const showInline = vi.fn();

    let currentClient: { id: string } | null = { id: "conn-1" };
    let rejectOpen!: (err: Error) => void;

    await createRoot(async (dispose) => {
      const writer = createSettingsWriter({
        client: () => currentClient,
        showInline,
      });
      const pending = writer.run({
        setting: "MCP provider",
        write: () => new Promise((_, rej) => { rejectOpen = rej; }),
      });
      currentClient = { id: "conn-2" };
      const abortErr = new DOMException("Backend connection changed.", "AbortError");
      rejectOpen(abortErr);
      await pending;
      dispose();
    });

    expect(showInline).toHaveBeenCalledTimes(1);
    expect(showInline.mock.calls[0]?.[0]).toBe(
      "Could not confirm that MCP provider was saved: Backend connection changed.",
    );
    expect(showInline.mock.calls[0]?.[2]).toBe("unconfirmed");
    expect(appNotices(notices)).toHaveLength(0);

    // Also reports as an app notice when the page closed before the abort settled.
    const noticesClosed = createNoticeStore();
    registerNoticePublisher(noticesClosed);
    let closedClient: { id: string } | null = { id: "conn-a" };
    let rejectClosed!: (err: Error) => void;
    let closedPromise!: Promise<unknown>;

    createRoot((dispose) => {
      const writer = createSettingsWriter({
        client: () => closedClient,
        showInline: vi.fn(),
      });
      closedPromise = writer.run({
        setting: "MCP provider",
        write: () => new Promise((_, rej) => { rejectClosed = rej; }),
      });
      closedClient = null;
      dispose();
    });

    rejectClosed(new DOMException("Backend connection changed.", "AbortError"));
    await closedPromise;

    expect(appNotices(noticesClosed)).toMatchObject([
      {
        severity: "error",
        title: "Could not confirm that MCP provider was saved",
        message: "Backend connection changed.",
      },
    ]);
  });

  it("shows the real reason instead of 'could not confirm' when the host answered before connection changed", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const showInline = vi.fn();

    let currentClient: { id: string } | null = { id: "conn-1" };
    let rejectApi!: (err: Error) => void;
    let rejectCaller!: (err: Error) => void;

    await createRoot(async (dispose) => {
      const writer = createSettingsWriter({
        client: () => currentClient,
        showInline,
      });
      const pApi = writer.run({
        setting: "Approvals policy",
        write: () => new Promise((_, rej) => { rejectApi = rej; }),
      });
      currentClient = { id: "conn-2" };
      rejectApi(new LycaonApiError("invalid policy rule", 400, "invalid_request"));
      await pApi;

      const pCaller = writer.run({
        setting: "Saved approvals",
        write: (attempt) =>
          new Promise((_, rej) => {
            rejectCaller = (err) => {
              attempt.markAnswered();
              rej(err);
            };
          }),
      });
      currentClient = { id: "conn-3" };
      rejectCaller(new Error("2 of 3 grants failed"));
      await pCaller;
      dispose();
    });

    expect(showInline).toHaveBeenCalledTimes(2);
    expect(showInline.mock.calls[0]?.[0]).toBe("invalid policy rule");
    expect(showInline.mock.calls[0]?.[2]).toBe("write");
    expect(showInline.mock.calls[1]?.[0]).toBe("2 of 3 grants failed");
    expect(showInline.mock.calls[1]?.[2]).toBe("write");
  });

  it("stays silent only when explicitly cancelled or superseded by caller", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const showInline = vi.fn();

    await createRoot(async (dispose) => {
      const writer = createSettingsWriter({ showInline });
      await writer.run({
        setting: "Web research",
        isSuperseded: () => true,
        write: () => Promise.reject(new Error("stale save failed")),
      });
      await writer.run({
        setting: "Web research",
        isCancelled: () => true,
        write: () => Promise.reject(new Error("user cancelled")),
      });
      dispose();
    });

    expect(showInline).not.toHaveBeenCalled();
    expect(appNotices(notices)).toHaveLength(0);
  });

  it("catches throwing callbacks, always runs onFinally, never rejects, and reports post-save throws as refresh failures while still reloading", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const showInline = vi.fn();
    const onFinallySuccess = vi.fn();
    const reloadAfterSuccessThrow = vi.fn().mockResolvedValue(undefined);
    const onFinallyError = vi.fn();

    await createRoot(async (dispose) => {
      const writer = createSettingsWriter({ showInline });
      await expect(
        writer.run({
          setting: "Pricing source",
          write: () => Promise.resolve("ok"),
          onSuccess: () => {
            throw new Error("store update exploded");
          },
          reload: reloadAfterSuccessThrow,
          onFinally: onFinallySuccess,
        }),
      ).resolves.toBe("ok");

      await expect(
        writer.run({
          setting: "Pricing source",
          write: () => Promise.resolve("ok"),
          onFinally: () => {
            throw new Error("cleanup exploded");
          },
        }),
      ).resolves.toBe("ok");

      await expect(
        writer.run({
          setting: "Pricing source",
          write: () => Promise.reject(new Error("write failed")),
          onError: () => {
            throw new Error("rollback exploded");
          },
          onFinally: onFinallyError,
        }),
      ).resolves.toBeUndefined();
      dispose();
    });

    expect(reloadAfterSuccessThrow).toHaveBeenCalledTimes(1);
    expect(onFinallySuccess).toHaveBeenCalledTimes(1);
    expect(onFinallyError).toHaveBeenCalledTimes(1);
    expect(showInline).toHaveBeenCalledWith(
      "Saved Pricing source, but the page could not be refreshed: store update exploded",
      expect.any(Error),
      "reload",
    );
    expect(showInline).toHaveBeenCalledWith(
      "Saved Pricing source, but the page could not be refreshed: cleanup exploded",
      expect.any(Error),
      "reload",
    );
    expect(showInline).toHaveBeenCalledWith("write failed", expect.any(Error), "write");
  });

  it("skips onSuccess and reload on a replaced connection, but runs them after page close when connection and project match", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);

    let currentClient: { id: string } | null = { id: "conn-1" };
    let resolveReplaced!: (v: string) => void;
    const onSuccessReplaced = vi.fn();
    const reloadReplaced = vi.fn().mockResolvedValue(undefined);
    const onFinallyReplaced = vi.fn();

    await createRoot(async (dispose) => {
      const writer = createSettingsWriter({
        client: () => currentClient,
        showInline: vi.fn(),
      });
      const pending = writer.run({
        setting: "Approvals policy",
        write: () => new Promise<string>((res) => { resolveReplaced = res; }),
        onSuccess: onSuccessReplaced,
        reload: reloadReplaced,
        onFinally: onFinallyReplaced,
      });
      currentClient = { id: "conn-2" };
      resolveReplaced("stale-result");
      await pending;
      dispose();
    });

    expect(onSuccessReplaced).not.toHaveBeenCalled();
    expect(reloadReplaced).not.toHaveBeenCalled();
    expect(onFinallyReplaced).toHaveBeenCalledTimes(1);

    // Same connection & project, but page closes before write resolves: onSuccess & reload MUST still run.
    let resolveClosed!: (v: string) => void;
    const onSuccessClosed = vi.fn();
    const reloadClosed = vi.fn().mockResolvedValue(undefined);
    const stableClient = { id: "conn-stable" };
    let closedPromise!: Promise<unknown>;

    createRoot((dispose) => {
      const writer = createSettingsWriter({
        client: () => stableClient,
        projectId: () => "proj-1",
        showInline: vi.fn(),
      });
      closedPromise = writer.run({
        setting: "Providers",
        write: () => new Promise<string>((res) => { resolveClosed = res; }),
        onSuccess: onSuccessClosed,
        reload: reloadClosed,
      });
      dispose();
    });

    resolveClosed("fresh-result");
    await closedPromise;

    expect(onSuccessClosed).toHaveBeenCalledTimes(1);
    expect(reloadClosed).toHaveBeenCalledTimes(1);
  });

  it("rolls host data back only on the connection the failed write used, but always tells the caller", async () => {
    registerNoticePublisher(createNoticeStore());
    let currentClient = { id: "conn-1" };
    let reject!: (err: Error) => void;
    const calls: string[] = [];

    await createRoot(async (dispose) => {
      const writer = createSettingsWriter({ client: () => currentClient, showInline: vi.fn() });
      const start = (name: string) => writer.run({
        setting: "Review settings",
        write: () => new Promise((_, rej) => { reject = rej; }),
        onError: () => { calls.push(`${name} error`); },
        rollback: () => { calls.push(`${name} rollback`); },
      });
      const same = start("same");
      reject(new Error("refused"));
      await same;
      const replaced = start("replaced");
      currentClient = { id: "conn-2" };
      reject(new Error("refused"));
      await replaced;
      dispose();
    });

    expect(calls).toEqual(["same error", "same rollback", "replaced error"]);
  });

  it("reports reload failures with the reload error detail instead of the write formatter", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const showInline = vi.fn();

    await createRoot(async (dispose) => {
      const writer = createSettingsWriter({
        showInline,
        formatError: () => "Could not save providers",
      });
      await writer.run({
        setting: "Providers",
        write: () => Promise.resolve("saved"),
        reload: () => Promise.reject(new Error("refresh timeout")),
      });
      dispose();
    });

    expect(showInline).toHaveBeenCalledTimes(1);
    const message = String(showInline.mock.calls[0]?.[0] ?? "");
    expect(message).toBe("Saved Providers, but the page could not be refreshed: refresh timeout");
    expect(message).not.toContain("Could not save");
    expect(appNotices(notices)).toHaveLength(0);
  });
});
