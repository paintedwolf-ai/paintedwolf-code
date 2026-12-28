import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, waitFor } from "@solidjs/testing-library";
import { CacheSettingsPanel } from "./CacheSettingsPanel.tsx";
import {
  CACHE_SETTINGS_COPY,
  cacheBucketCopy,
  cacheClearDecision,
} from "../../../settings/storage/cache-settings-copy.ts";
import type { LocalDataStatus } from "../../../api/types.ts";

const sampleStatus = (): LocalDataStatus => ({
  buckets: [
    { id: "web_index", present: true, bytes: 2048 },
    { id: "fetch_cache", present: false },
    { id: "osv_cache", present: false },
    { id: "modelfeed", present: false },
    { id: "browser_cache", present: false },
    { id: "debug_logs", present: false },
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
      expect(confirmSpy).toHaveBeenCalled();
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
      expect(confirmSpy).toHaveBeenCalled();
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

  it("displays refreshed bucket sizes after clearing session_scratch and distinguishes rebuildable control", async () => {
    const confirmMessages: string[] = [];
    const confirmSpy = vi.spyOn(window, "confirm").mockImplementation((msg) => {
      confirmMessages.push(String(msg ?? ""));
      return true;
    });
    const clearLocalData = vi.fn().mockImplementation(async ({ buckets }: { buckets: string[] }) => ({
      results: buckets.map((id) => ({ id, ok: true })),
    }));
    const getLocalData = vi
      .fn<() => Promise<LocalDataStatus>>()
      // Initial: both rebuildable web_index and session_scratch present.
      .mockResolvedValueOnce({
        buckets: [
          { id: "web_index", present: true, bytes: 4096 },
          { id: "session_scratch", present: true, bytes: 8192 },
        ],
      })
      // Refreshed status after clearing session_scratch reports remaining bytes (2048 B).
      .mockResolvedValueOnce({
        buckets: [
          { id: "web_index", present: true, bytes: 4096 },
          { id: "session_scratch", present: true, bytes: 2048 },
        ],
      })
      // Refreshed status after clearing rebuildable web_index reports empty.
      .mockResolvedValueOnce({
        buckets: [
          { id: "web_index", present: false, bytes: 0 },
          { id: "session_scratch", present: true, bytes: 2048 },
        ],
      });

    const client = { getLocalData, clearLocalData };
    const { getByTestId } = render(() => (
      <CacheSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("cache-clear-session_scratch")).toBeTruthy();
    });
    fireEvent.click(getByTestId("cache-clear-session_scratch"));

    await waitFor(() => {
      expect(clearLocalData).toHaveBeenCalledWith({ buckets: ["session_scratch"] });
      expect(getByTestId("cache-presence-session_scratch").textContent).toBe("2.0 KB");
    });
    expect(getByTestId("cache-presence-session_scratch").getAttribute("data-present")).toBe("true");
    const scratchDecision = cacheClearDecision(["session_scratch"]);
    expect(scratchDecision.recovery).toBe("non_recoverable");
    expect(confirmMessages[0]).toBe(scratchDecision.message);

    // Contrast with rebuildable control bucket.
    fireEvent.click(getByTestId("cache-clear-web_index"));
    await waitFor(() => {
      expect(clearLocalData).toHaveBeenCalledWith({ buckets: ["web_index"] });
      expect(getByTestId("cache-presence-web_index").textContent).toBe(CACHE_SETTINGS_COPY.empty);
    });
    expect(getByTestId("cache-presence-web_index").getAttribute("data-present")).toBe("false");
    const rebuildableDecision = cacheClearDecision(["web_index"]);
    expect(rebuildableDecision.recovery).toBe("rebuildable");
    expect(confirmMessages[1]).toBe(rebuildableDecision.message);
    confirmSpy.mockRestore();
  });

  it("cancels session_scratch clear without mutating selected buckets", async () => {
    const confirmSpy = vi.spyOn(window, "confirm").mockReturnValue(false);
    const clearLocalData = vi.fn();
    const client = {
      getLocalData: vi.fn().mockResolvedValue({
        buckets: [
          { id: "web_index", present: true, bytes: 2048 },
          { id: "session_scratch", present: true, bytes: 4096 },
        ],
      }),
      clearLocalData,
    };

    const { getByTestId } = render(() => (
      <CacheSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("cache-clear-session_scratch")).toBeTruthy();
    });
    fireEvent.click(getByTestId("cache-clear-session_scratch"));

    await waitFor(() => {
      expect(confirmSpy).toHaveBeenCalledOnce();
    });
    expect(clearLocalData).not.toHaveBeenCalled();
    expect(getByTestId("cache-presence-session_scratch").getAttribute("data-present")).toBe("true");
    confirmSpy.mockRestore();
  });

  it("surfaces partial refusal on mixed clear-all (including debug logs) while refreshing cleared vs retained buckets", async () => {
    let confirmMsg = "";
    const confirmSpy = vi.spyOn(window, "confirm").mockImplementation((msg) => {
      confirmMsg = String(msg ?? "");
      return true;
    });
    const clearLocalData = vi.fn().mockResolvedValue({
      results: [
        { id: "web_index", ok: true },
        { id: "debug_logs", ok: true },
        { id: "session_scratch", ok: false, code: "scratch_in_use", message: "Active chat scratch retained" },
      ],
    });
    const getLocalData = vi
      .fn<() => Promise<LocalDataStatus>>()
      .mockResolvedValueOnce({
        buckets: [
          { id: "web_index", present: true, bytes: 2048 },
          { id: "debug_logs", present: true, bytes: 1024 },
          { id: "session_scratch", present: true, bytes: 4096 },
        ],
      })
      .mockResolvedValueOnce({
        buckets: [
          { id: "web_index", present: false, bytes: 0 },
          { id: "debug_logs", present: false, bytes: 0 },
          { id: "session_scratch", present: true, bytes: 4096 },
        ],
      });

    const client = { getLocalData, clearLocalData };
    const { getByTestId, queryByTestId } = render(() => (
      <CacheSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(getByTestId("cache-clear-all")).toBeTruthy();
    });
    fireEvent.click(getByTestId("cache-clear-all"));

    const expectedDecision = cacheClearDecision(["web_index", "debug_logs", "session_scratch"]);
    await waitFor(() => {
      expect(clearLocalData).toHaveBeenCalledWith({
        buckets: ["web_index", "debug_logs", "session_scratch"],
      });
      expect(getByTestId("cache-clear-error").textContent).toContain("Active chat scratch retained");
      expect(getByTestId("cache-presence-web_index").getAttribute("data-present")).toBe("false");
      expect(getByTestId("cache-presence-debug_logs").getAttribute("data-present")).toBe("false");
      expect(getByTestId("cache-presence-session_scratch").getAttribute("data-present")).toBe("true");
    });
    expect(expectedDecision.recovery).toBe("mixed");
    expect(expectedDecision.permanentBucketIds).toEqual(["debug_logs", "session_scratch"]);
    expect(confirmMsg).toBe(expectedDecision.message);
    expect(confirmMsg).toContain(cacheBucketCopy("debug_logs").label);
    expect(confirmMsg).toContain(cacheBucketCopy("session_scratch").label);
    expect(queryByTestId("cache-clear-status")).toBeNull();
    confirmSpy.mockRestore();
  });
});
