import { describe, expect, it, vi } from "vitest";
import type { BackendConnection } from "../../platform/connection/backend.ts";
import type { HistoryRetentionRequest } from "../types.ts";
import { createStorageClient } from "./storage.ts";

const sampleRequest: HistoryRetentionRequest = {
  policy: {
    version: 1,
    revision: 1,
    suspended: false,
    recordings: { mode: "forever" },
    checkpoints: { mode: "forever" },
    source_revisions: { mode: "forever" },
    scan_detail: { mode: "forever" },
    receipt_detail: { mode: "forever" },
  },
  preview_token: "review-1",
};

describe("createStorageClient history retention query parameters", () => {
  it("sends project_id in the query string for preview and prune, and omits it from policy PATCH", async () => {
    const j = vi.fn(async () => ({}));
    const client = createStorageClient(j as never, {} as BackendConnection);

    await client.previewHistoryRetention(sampleRequest, "proj-a");
    expect(j).toHaveBeenLastCalledWith("/v1/history-storage/preview?project_id=proj-a", {
      method: "POST",
      body: JSON.stringify(sampleRequest),
    });

    await client.pruneHistory(sampleRequest, "proj-a");
    expect(j).toHaveBeenLastCalledWith("/v1/history-storage/prune?project_id=proj-a", {
      method: "POST",
      body: JSON.stringify(sampleRequest),
    });

    await client.updateHistoryStorage(sampleRequest);
    expect(j).toHaveBeenLastCalledWith("/v1/history-storage", {
      method: "PATCH",
      body: JSON.stringify(sampleRequest),
    });
  });
});
