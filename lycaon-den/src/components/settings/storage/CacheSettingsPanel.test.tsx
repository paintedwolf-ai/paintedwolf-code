import { afterEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { ConfirmDestructiveHost } from "../../ConfirmDestructiveDialog.tsx";
import { CacheSettingsPanel } from "./CacheSettingsPanel.tsx";
import { CACHE_SETTINGS_COPY, cacheBucketCopy } from "../../../settings/storage/cache-settings-copy.ts";
import type { LocalDataStatus } from "../../../api/types.ts";

const sampleStatus = (): LocalDataStatus => ({
  buckets: [
    { id: "web_index", present: true, rebuildable: true, bytes: 2048 },
    { id: "fetch_cache", present: false, rebuildable: true },
    { id: "osv_cache", present: false, rebuildable: true },
    { id: "modelfeed", present: false, rebuildable: true },
    { id: "browser_cache", present: false, rebuildable: true },
    { id: "debug_logs", present: false, rebuildable: false },
  ],
});

describe("CacheSettingsPanel", () => {
  it("renders host buckets with mapped labels", async () => {
    const client = {
      getLocalData: vi.fn().mockResolvedValue(sampleStatus()),
      clearLocalData: vi.fn(),
    };

    const { getByTestId } = render(() => (
      <CacheSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("cache-bucket-web_index")).toBeTruthy();
    });
    expect(getByTestId("cache-bucket-web_index").textContent).toContain(
      "Web research index",
    );
    expect(getByTestId("cache-presence-web_index").textContent).toContain(
      "2.0 KB",
    );
    expect(getByTestId("cache-presence-fetch_cache").textContent).toContain(
      CACHE_SETTINGS_COPY.empty,
    );
    expect(client.getLocalData).toHaveBeenCalled();
  });

  it("requires confirm before clear and posts host ids from GET", async () => {
    const confirmSpy = vi.spyOn(window, "confirm").mockReturnValue(true);
    const clearLocalData = vi.fn().mockResolvedValue({
      results: [{ id: "web_index", ok: true }],
    });
    const client = {
      getLocalData: vi
        .fn()
        .mockResolvedValueOnce(sampleStatus())
        .mockResolvedValueOnce({
          buckets: sampleStatus().buckets.map((b) =>
            b.id === "web_index" ? { ...b, present: false, bytes: 0 } : b,
          ),
                }),
      clearLocalData,
    };

    const { getByTestId } = render(() => (
      <CacheSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("cache-clear-web_index")).toBeTruthy();
    });
    fireEvent.click(getByTestId("cache-clear-web_index"));

    await waitFor(() => {
      expect(confirmSpy).toHaveBeenCalledWith(
        expect.stringContaining(cacheBucketCopy("web_index").label),
      );
      expect(confirmSpy).toHaveBeenCalledWith(
        expect.stringContaining("This can be rebuilt later."),
      );
      expect(clearLocalData).toHaveBeenCalledWith({ buckets: ["web_index"] });
    });

    confirmSpy.mockRestore();
  });

  it("does not clear when confirm is cancelled", async () => {
    const confirmSpy = vi.spyOn(window, "confirm").mockReturnValue(false);
    const clearLocalData = vi.fn();
    const client = {
      getLocalData: vi.fn().mockResolvedValue(sampleStatus()),
      clearLocalData,
    };

    const { getByTestId } = render(() => (
      <CacheSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("cache-clear-all")).toBeTruthy();
    });
    fireEvent.click(getByTestId("cache-clear-all"));

    await waitFor(() => {
      expect(confirmSpy).toHaveBeenCalledWith(
        expect.stringContaining(CACHE_SETTINGS_COPY.clearAllLabel),
      );
      expect(confirmSpy).toHaveBeenCalledWith(
        expect.stringContaining(cacheBucketCopy("web_index").label),
      );
      expect(confirmSpy).toHaveBeenCalledWith(
        expect.stringContaining(cacheBucketCopy("debug_logs").label),
      );
    });
    expect(clearLocalData).not.toHaveBeenCalled();
    confirmSpy.mockRestore();
  });

  it("disables clear on empty buckets", async () => {
    const client = {
      getLocalData: vi.fn().mockResolvedValue(sampleStatus()),
      clearLocalData: vi.fn(),
    };

    const { getByTestId } = render(() => (
      <CacheSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("cache-clear-fetch_cache")).toBeTruthy();
    });
    expect(
      (getByTestId("cache-clear-fetch_cache") as HTMLButtonElement).disabled,
    ).toBe(true);
    expect(
      (getByTestId("cache-clear-web_index") as HTMLButtonElement).disabled,
    ).toBe(false);
  });

  it("shows connect hint without client", () => {
    const { getByTestId, queryByTestId } = render(() => (
      <CacheSettingsPanel client={null} />
    ));
    expect(getByTestId("cache-connect-hint").textContent).toContain(
      CACHE_SETTINGS_COPY.connectHint,
    );
    expect(queryByTestId("cache-bucket-list")).toBeNull();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.querySelector(".den-dialog-backdrop")?.remove();
  });

  it("reports per-bucket clear failures, reloads the list, and re-enables the button", async () => {
    vi.spyOn(window, "confirm").mockReturnValue(true);
    const clearLocalData = vi
      .fn()
      .mockResolvedValueOnce({
        results: [{ id: "web_index", ok: false, message: "disk busy" }],
      })
      .mockResolvedValueOnce({
        results: [{ id: "web_index", ok: true }],
      });
    const getLocalData = vi
      .fn()
      .mockResolvedValueOnce(sampleStatus())
      .mockResolvedValueOnce(sampleStatus())
      .mockResolvedValueOnce({
        buckets: sampleStatus().buckets.map((b) =>
          b.id === "web_index" ? { ...b, present: false, bytes: 0 } : b,
        ),
      });
    const client = { getLocalData, clearLocalData };

    const { getByTestId, queryByTestId } = render(() => (
      <CacheSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("cache-clear-web_index")).toBeTruthy();
    });
    fireEvent.click(getByTestId("cache-clear-web_index"));

    await waitFor(() => {
      expect(getByTestId("cache-clear-error").textContent).toContain("disk busy");
      expect(getLocalData).toHaveBeenCalledTimes(2);
    });
    expect(queryByTestId("cache-clear-status")).toBeNull();
    const retryButton = getByTestId("cache-clear-web_index") as HTMLButtonElement;
    expect(retryButton.disabled).toBe(false);

    fireEvent.click(retryButton);
    await waitFor(() => {
      expect(clearLocalData).toHaveBeenCalledTimes(2);
      expect(getByTestId("cache-clear-status").textContent).toContain(
        CACHE_SETTINGS_COPY.cleared,
      );
    });
  });

  it("reports rejected clear calls and keeps the button usable for retry", async () => {
    vi.spyOn(window, "confirm").mockReturnValue(true);
    const clearLocalData = vi
      .fn()
      .mockRejectedValueOnce(new Error("host unreachable"))
      .mockResolvedValueOnce({
        results: [{ id: "web_index", ok: true }],
      });
    const getLocalData = vi
      .fn()
      .mockResolvedValueOnce(sampleStatus())
      .mockResolvedValueOnce({
        buckets: sampleStatus().buckets.map((b) =>
          b.id === "web_index" ? { ...b, present: false, bytes: 0 } : b,
        ),
      });
    const client = { getLocalData, clearLocalData };

    const { getByTestId, queryByTestId } = render(() => (
      <CacheSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("cache-clear-web_index")).toBeTruthy();
    });
    fireEvent.click(getByTestId("cache-clear-web_index"));

    await waitFor(() => {
      expect(getByTestId("cache-clear-error").textContent).toContain(
        "host unreachable",
      );
    });
    expect(queryByTestId("cache-clear-status")).toBeNull();
    expect(getLocalData).toHaveBeenCalledTimes(1);
    const retryButton = getByTestId("cache-clear-web_index") as HTMLButtonElement;
    expect(retryButton.disabled).toBe(false);

    fireEvent.click(retryButton);
    await waitFor(() => {
      expect(clearLocalData).toHaveBeenCalledTimes(2);
      expect(getLocalData).toHaveBeenCalledTimes(2);
      expect(getByTestId("cache-clear-status").textContent).toContain(
        CACHE_SETTINGS_COPY.cleared,
      );
    });
  });

  it("clear-all dialog names the exact rebuildable and non-rebuildable kinds sent", async () => {
    const fixture: LocalDataStatus = {
      buckets: [
        { id: "web_index", present: true, rebuildable: true, bytes: 1024 },
        { id: "scan_scratch", present: true, rebuildable: true, bytes: 512 },
        { id: "debug_logs", present: true, rebuildable: false, bytes: 256 },
        { id: "session_scratch", present: true, rebuildable: false, bytes: 128 },
        { id: "pricing_cache", present: true, rebuildable: undefined as unknown as boolean, bytes: 64 },
      ],
    };
    const clearLocalData = vi.fn().mockResolvedValue({
      results: fixture.buckets.map((b) => ({ id: b.id, ok: true })),
    });
    const client = {
      getLocalData: vi.fn().mockResolvedValue(fixture),
      clearLocalData,
    };

    const { getByTestId, unmount } = render(() => (
      <>
        <CacheSettingsPanel client={client as never} />
        <ConfirmDestructiveHost />
      </>
    ));

    await waitFor(() => {
      expect(getByTestId("cache-clear-all")).toBeTruthy();
    });
    fireEvent.click(getByTestId("cache-clear-all"));

    const dialog = await waitFor(() => screen.getByTestId("confirm-destructive-dialog"));
    const lines = Array.from(dialog.querySelectorAll(".den-dialog__hint")).map((el) => el.textContent ?? "");
    const rebuildableHeadingIdx = lines.indexOf("Can be rebuilt later:");
    const nonRebuildableHeadingIdx = lines.indexOf("Can’t be rebuilt:");
    const keepNoteIdx = lines.indexOf(CACHE_SETTINGS_COPY.durableKeepNote);
    expect(rebuildableHeadingIdx).toBeGreaterThan(0);
    expect(nonRebuildableHeadingIdx).toBeGreaterThan(rebuildableHeadingIdx);
    expect(keepNoteIdx).toBeGreaterThan(nonRebuildableHeadingIdx);

    const rebuildableListed = lines.slice(rebuildableHeadingIdx + 1, nonRebuildableHeadingIdx);
    const nonRebuildableListed = lines.slice(nonRebuildableHeadingIdx + 1, keepNoteIdx);
    expect(rebuildableListed).toEqual([
      `• ${cacheBucketCopy("web_index").label}`,
      `• ${cacheBucketCopy("scan_scratch").label}`,
    ]);
    expect(nonRebuildableListed).toEqual([
      `• ${cacheBucketCopy("debug_logs").label}`,
      `• ${cacheBucketCopy("session_scratch").label}`,
      `• ${cacheBucketCopy("pricing_cache").label}`,
    ]);

    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await waitFor(() => {
      expect(clearLocalData).toHaveBeenCalledWith({
        buckets: ["web_index", "scan_scratch", "debug_logs", "session_scratch", "pricing_cache"],
      });
    });
    unmount();
  });
});
