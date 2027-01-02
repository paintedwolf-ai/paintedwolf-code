import { describe, expect, it, vi } from "vitest";
import { clearWebIndexViaLocalData } from "./local-data-actions.ts";

describe("local-data-actions", () => {
  it("clears web_index via local-data then refreshes index status", async () => {
    const client = {
      clearLocalData: vi.fn().mockResolvedValue({
        results: [{ id: "web_index", ok: true }],
      }),
      getWebResearchIndex: vi.fn().mockResolvedValue({
        available: true,
        docs: 0,
        warming: true,
        activity: [],
      }),
    };

    const status = await clearWebIndexViaLocalData(client as never);
    expect(client.clearLocalData).toHaveBeenCalledWith({ buckets: ["web_index"] });
    expect(client.getWebResearchIndex).toHaveBeenCalled();
    expect(status.docs).toBe(0);
  });

  it("throws and skips refresh when a clear result item failed", async () => {
    const client = {
      clearLocalData: vi.fn().mockResolvedValue({
        results: [{ id: "web_index", ok: false, code: "busy", message: "index locked" }],
      }),
      getWebResearchIndex: vi.fn(),
    };

    await expect(clearWebIndexViaLocalData(client as never)).rejects.toThrow(
      "index locked",
    );
    expect(client.getWebResearchIndex).not.toHaveBeenCalled();
  });

  it("throws when web_index completion is missing from clear results", async () => {
    const client = {
      clearLocalData: vi.fn().mockResolvedValue({ results: [] }),
      getWebResearchIndex: vi.fn(),
    };

    await expect(clearWebIndexViaLocalData(client as never)).rejects.toThrow(
      "did not report completion",
    );
    expect(client.getWebResearchIndex).not.toHaveBeenCalled();
  });
});
