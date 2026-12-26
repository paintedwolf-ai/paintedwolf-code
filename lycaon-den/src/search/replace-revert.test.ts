import { describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../api/http.ts";
import { stubClient } from "../test/client-fixture.ts";
import { revertReplaceBatch } from "./replace-revert.ts";

function fixture() {
  const methods = {
    getProjectSource: vi.fn(async () => ({ file_id: "file-a" })),
    listProjectSourceVersions: vi.fn(async () => ({
      versions: [{ batch_id: "batch", effect_id: "effect-a", content_sha256: "after" }], next_cursor: undefined as string | undefined,
    })),
    restoreProjectSourceComparison: vi.fn(async () => ({
      previous_version_id: "version-after", file_id: "file-a", root_id: "r", path: "a.txt", state: "content", sha256: "before", changed: true,
    })),
  };
  return { methods, client: stubClient(methods) };
}

const targets = [{ root_id: "r", path: "a.txt" }];

describe("revertReplaceBatch", () => {
  it("restores the start of the replacement over its own result", async () => {
    const { client, methods } = fixture();
    expect(await revertReplaceBatch(client, "p", "batch", targets)).toEqual({ ok: 1, skipped: [] });
    expect(methods.restoreProjectSourceComparison).toHaveBeenCalledWith("p", expect.objectContaining({
      comparison: { kind: "effect", effect_id: "effect-a" }, base: { state: "content", sha256: "after" }, path: "a.txt", root_id: "r",
    }), undefined);
  });

  it("keeps edits saved after the replacement", async () => {
    const { client, methods } = fixture();
    methods.restoreProjectSourceComparison.mockRejectedValueOnce(new LycaonApiError("Changed", 409, "source_write_conflict"));
    expect(await revertReplaceBatch(client, "p", "batch", targets))
      .toEqual({ ok: 0, skipped: [{ path: "a.txt", reason: "changed since replacement" }] });
  });

  it("finds retained batch history across pages independent of presentation watermarks", async () => {
    const { client, methods } = fixture();
    methods.listProjectSourceVersions.mockResolvedValueOnce({ versions: [], next_cursor: "retained-page-2" });
    expect((await revertReplaceBatch(client, "p", "batch", targets)).ok).toBe(1);
    expect(methods.listProjectSourceVersions).toHaveBeenNthCalledWith(2, "p", { fileId: "file-a" }, {
      lane: "retained", limit: 100, cursor: "retained-page-2",
    });
  });

  it("reports unavailable history and continues with other files", async () => {
    const { client, methods } = fixture();
    methods.listProjectSourceVersions.mockRejectedValueOnce(new Error("History unavailable"));
    expect(await revertReplaceBatch(client, "p", "batch", [...targets, { root_id: "r", path: "b.txt" }]))
      .toEqual({ ok: 1, skipped: [{ path: "a.txt", reason: "History unavailable" }] });
  });
});
