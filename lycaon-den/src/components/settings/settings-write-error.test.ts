import { afterEach, describe, expect, it, vi } from "vitest";
import { APP_SCOPE, noticeScopeKey } from "../../notices/notice-scope.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import { reportSettingsWriteError } from "./settings-write-error.ts";

describe("reportSettingsWriteError", () => {
  afterEach(() => {
    registerNoticePublisher(null);
  });

  const appNotices = (store: ReturnType<typeof createNoticeStore>) =>
    store.index().get(noticeScopeKey(APP_SCOPE)) ?? [];

  it("shows inline and emits no app notice when the surface is visible", () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const showInline = vi.fn();

    reportSettingsWriteError({
      setting: "Host resource access",
      message: "permission denied",
      isVisible: () => true,
      showInline,
    });

    expect(showInline).toHaveBeenCalledTimes(1);
    expect(showInline).toHaveBeenCalledWith("permission denied");
    expect(appNotices(notices)).toHaveLength(0);
  });

  it("emits one app notice naming the setting and skips inline when the surface is gone", () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const showInline = vi.fn();

    reportSettingsWriteError({
      setting: "Host resource access",
      message: "disk full",
      isVisible: () => false,
      showInline,
    });

    expect(showInline).not.toHaveBeenCalled();
    expect(appNotices(notices)).toMatchObject([
      {
        severity: "error",
        code: "settings_write_failed",
        title: "Failed to save Host resource access",
        message: "disk full",
      },
    ]);
  });

  it("stays silent when a newer save superseded this one", () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const showInline = vi.fn();

    reportSettingsWriteError({
      setting: "Web research",
      message: "stale save failed",
      isVisible: () => false,
      showInline,
      superseded: true,
    });

    expect(showInline).not.toHaveBeenCalled();
    expect(appNotices(notices)).toHaveLength(0);
  });

  it("stays silent when cancelled explicitly or by AbortError", () => {
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const showInline = vi.fn();

    reportSettingsWriteError({
      setting: "MCP connection",
      message: "connection replaced",
      isVisible: () => false,
      showInline,
      cancelled: true,
    });

    const abortErr = new Error("aborted");
    abortErr.name = "AbortError";
    reportSettingsWriteError({
      setting: "MCP connection",
      message: "aborted",
      error: abortErr,
      isVisible: () => false,
      showInline,
    });

    expect(showInline).not.toHaveBeenCalled();
    expect(appNotices(notices)).toHaveLength(0);
  });
});
