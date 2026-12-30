import { createRoot } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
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

  it("keeps distinct notices when two different settings fail after the page closes", async () => {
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
        setting: "Budgets",
        write: () => new Promise((_, rej) => { rejectFirst = rej; }),
      });
      p2 = writer.run({
        setting: "Edit review",
        write: () => new Promise((_, rej) => { rejectSecond = rej; }),
      });
      dispose();
    });

    rejectFirst(new Error("budgets failed"));
    rejectSecond(new Error("review failed"));
    await Promise.all([p1, p2]);

    expect(showInline).not.toHaveBeenCalled();
    const published = appNotices(notices);
    expect(published).toHaveLength(2);
    expect(published).toMatchObject([
      {
        severity: "error",
        title: "Failed to save Budgets",
        message: "budgets failed",
      },
      {
        severity: "error",
        title: "Failed to save Edit review",
        message: "review failed",
      },
    ]);
    expect(published[0]?.code).not.toBe(published[1]?.code);
  });

  it("reports unconfirmed save when connection is replaced while saving, even on an open page", async () => {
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
      rejectOpen(new Error("connection closed"));
      await pending;
      dispose();
    });

    expect(showInline).toHaveBeenCalledTimes(1);
    expect(showInline.mock.calls[0]?.[0]).toBe("Could not confirm that MCP provider was saved");
    expect(appNotices(notices)).toHaveLength(0);

    // Also reports as an app notice when the page closed before the rejection settled.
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

    rejectClosed(new Error("socket dropped"));
    await closedPromise;

    expect(appNotices(noticesClosed)).toMatchObject([
      {
        severity: "error",
        title: "Could not confirm that MCP provider was saved",
        message: "socket dropped",
      },
    ]);
  });

  it("stays silent when a newer save supersedes an earlier one or on AbortError", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const showInline = vi.fn();

    let rejectFirst!: (err: Error) => void;
    let resolveSecond!: () => void;

    await createRoot(async (dispose) => {
      const writer = createSettingsWriter({ showInline });
      const first = writer.run({
        setting: "Web research",
        supersede: true,
        write: () => new Promise((_, rej) => { rejectFirst = rej; }),
      });
      const second = writer.run({
        setting: "Web research",
        supersede: true,
        write: () => new Promise<void>((res) => { resolveSecond = res; }),
      });
      rejectFirst(new Error("stale save failed"));
      resolveSecond();
      await Promise.all([first, second]);

      const abortErr = new Error("aborted");
      abortErr.name = "AbortError";
      await writer.run({
        setting: "Web research",
        write: () => Promise.reject(abortErr),
      });
      dispose();
    });

    expect(showInline).not.toHaveBeenCalled();
    expect(appNotices(notices)).toHaveLength(0);
  });

  it("reports when reload fails after a successful save instead of swallowing it", async () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const showInline = vi.fn();

    await createRoot(async (dispose) => {
      const writer = createSettingsWriter({ showInline });
      await writer.run({
        setting: "Providers",
        write: () => Promise.resolve("saved"),
        reload: () => Promise.reject(new Error("refresh timeout")),
      });
      dispose();
    });

    expect(showInline).toHaveBeenCalledTimes(1);
    const message = String(showInline.mock.calls[0]?.[0] ?? "");
    expect(message).toContain("could not be refreshed");
    expect(message).not.toContain("Failed to save");
    expect(appNotices(notices)).toHaveLength(0);
  });
});
