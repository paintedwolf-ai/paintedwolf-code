import { stubClient } from "../test/client-fixture.ts";
import { applyFileUndo } from "../files/commands/file-mutations.ts";
import { resetProjectFilesForTests } from "../files/documents/project-files-buffer-lifecycle.ts";
import { publishLinkedFolder } from "../files/source/project-checkout-test-fixture.ts";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../api/http.ts";
import { revertReplaceBatch } from "./replace-revert.ts";

function fixture(sha256 = "after") {
  const comparisons: Record<string, { before: { availability: "available"; content: string; sha256: string }; after: { availability: "available"; content: string; sha256: string } }> = {
    "effect-other": {
      before: { availability: "available", content: "wrong-preimage", sha256: "before-other" },
      after: { availability: "available", content: "replacement", sha256: "after" },
    },
    "effect-a": {
      before: { availability: "available", content: "original", sha256: "before" },
      after: { availability: "available", content: "replacement", sha256: "after" },
    },
  };
  const methods = {
    getProjectSource: vi.fn(async () => ({
      file_id: "file-a", content: "replacement", sha256, encoding: "utf-8",
      binary: false, over_limit: false,
    })),
    listProjectSourceVersions: vi.fn(async () => ({
      versions: [
        { batch_id: "other-batch", effect_id: "effect-other" },
        { batch_id: "batch", effect_id: "effect-a" },
      ],
      next_cursor: undefined as string | undefined,
    })),
    getProjectSourceComparison: vi.fn(async (_projectId: string, query: { effectId?: string }) => {
      const match = query.effectId ? comparisons[query.effectId] : undefined;
      if (!match) {
        return {
          in_range: false,
          before: { availability: "unavailable", content: "", sha256: "" },
          after: { availability: "unavailable", content: "", sha256: "" },
        };
      }
      return { in_range: true, ...match };
    }),
    replaceProjectSource: vi.fn(async () => ({ sha256: "before" })),
  };
  return { methods, client: stubClient(methods) };
}

const targets = [{ root_id: "r", path: "a.txt" }];

describe("revertReplaceBatch", () => {
  afterEach(resetProjectFilesForTests);

  it("reverts the project-only replacement and undoes it while linked folders are displayed", async () => {
    const { client, methods } = fixture();
    publishLinkedFolder("p", "r", "wt-b");
    const report = await revertReplaceBatch(client, "p", "batch", targets);
    expect(report.ok).toBe(1);
    publishLinkedFolder("p", "r", "wt-c");
    expect((await applyFileUndo(client, "p", report.undos[0]!)).ok).toBe(true);
    expect(methods.getProjectSource).toHaveBeenCalledExactlyOnceWith("p", "a.txt", { rootId: "r", checkoutTarget: "project" });
    expect(methods.replaceProjectSource).toHaveBeenNthCalledWith(
      1, "p", expect.objectContaining({ content: "original", base_sha256: "after" }), undefined, { checkoutTarget: "project" },
    );
    expect(methods.replaceProjectSource).toHaveBeenNthCalledWith(
      2, "p", expect.objectContaining({ content: "replacement", base_sha256: "before" }), undefined, { checkoutTarget: "project" },
    );
  });

  it("restores the before-image guarded by the immutable batch after-image", async () => {
    const { client, methods } = fixture();
    const report = await revertReplaceBatch(client, "p", "batch", targets);
    expect(report.ok).toBe(1);
    expect(methods.getProjectSourceComparison).toHaveBeenCalledExactlyOnceWith("p", { effectId: "effect-a" });
    expect(methods.replaceProjectSource).toHaveBeenCalledWith("p", expect.objectContaining({
      content: "original", base_sha256: "after", path: "a.txt", root_id: "r",
    }), undefined, { checkoutTarget: "project" });
    expect(report.undos[0]).toMatchObject({ content: "replacement", baseSha256: "before" });
  });

  it("never overwrites edits saved after the replacement", async () => {
    const { client, methods } = fixture("newer-edits");
    const report = await revertReplaceBatch(client, "p", "batch", targets);
    expect(report).toMatchObject({ ok: 0, skipped: [{ path: "a.txt", reason: "changed since replacement" }] });
    expect(methods.replaceProjectSource).not.toHaveBeenCalled();
  });

  it("finds retained batch history across pages independent of presentation watermarks", async () => {
    const { client, methods } = fixture();
    methods.listProjectSourceVersions.mockResolvedValueOnce({
      versions: [{ batch_id: "other-batch", effect_id: "effect-other" }],
      next_cursor: "retained-page-2",
    });
    const report = await revertReplaceBatch(client, "p", "batch", targets);
    expect(report.ok).toBe(1);
    expect(methods.listProjectSourceVersions).toHaveBeenNthCalledWith(2, "p", { fileId: "file-a" }, {
      lane: "retained", limit: 100, cursor: "retained-page-2",
    });
    expect(methods.getProjectSourceComparison).toHaveBeenCalledExactlyOnceWith("p", { effectId: "effect-a" });
    expect(methods.replaceProjectSource).toHaveBeenCalledWith("p", expect.objectContaining({
      content: "original", base_sha256: "after", path: "a.txt", root_id: "r",
    }), undefined, { checkoutTarget: "project" });
  });

  it("skips with history unavailable when the target batch is absent across all pages", async () => {
    const { client, methods } = fixture();
    methods.listProjectSourceVersions
      .mockResolvedValueOnce({
        versions: [{ batch_id: "other-batch", effect_id: "effect-other" }],
        next_cursor: "retained-page-2",
      })
      .mockResolvedValueOnce({
        versions: [{ batch_id: "another-batch", effect_id: "effect-other" }],
        next_cursor: undefined,
      });
    const report = await revertReplaceBatch(client, "p", "batch", targets);
    expect(report).toMatchObject({ ok: 0, skipped: [{ path: "a.txt", reason: "history unavailable" }] });
    expect(methods.getProjectSourceComparison).not.toHaveBeenCalled();
    expect(methods.replaceProjectSource).not.toHaveBeenCalled();
  });

  it("reports unavailable history and continues with other files", async () => {
    const { client, methods } = fixture();
    methods.listProjectSourceVersions.mockRejectedValueOnce(new Error("History unavailable"));
    const report = await revertReplaceBatch(client, "p", "batch", [
      ...targets, { root_id: "r", path: "b.txt" },
    ]);
    expect(report.ok).toBe(1);
    expect(report.skipped).toEqual([{ path: "a.txt", reason: "History unavailable" }]);
  });

  it("keeps the compare-and-swap guard through the actual write", async () => {
    const { client, methods } = fixture();
    methods.replaceProjectSource.mockRejectedValueOnce(new LycaonApiError("Changed", 409, "source_write_conflict"));
    const report = await revertReplaceBatch(client, "p", "batch", targets);
    expect(report.ok).toBe(0);
    expect(report.skipped).toEqual([{ path: "a.txt", reason: "changed since" }]);
  });
});
