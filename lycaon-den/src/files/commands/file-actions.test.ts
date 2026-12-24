import { describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import type { SourceTip } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import {
  restoreCommitState,
  restoreComparisonStart,
  restoreFileVersion,
  writeFileContent,
} from "./file-mutations.ts";

const base: SourceTip = { state: "content", sha256: "seen-sha" };
const file = { rootId: "r1", path: "src/a.ts" };

/** Every way Den restores a file, over the one host answer they share. */
const restores = {
  "a retained version": (answer: () => Promise<unknown>) => {
    const send = vi.fn(answer);
    return { send, run: () => restoreFileVersion(stubClient({ restoreProjectSourceVersion: send }), "p1",
      { ...file, versionId: "version-1", fileId: "file-a", base }, "session-1") };
  },
  "a commit": (answer: () => Promise<unknown>) => {
    const send = vi.fn(answer);
    return { send, run: () => restoreCommitState(stubClient({ restoreProjectSourceCommitState: send }), "p1",
      { ...file, commit: "abcdef1234567", fileId: "file-a", sourcePath: "src/a.ts", blobOid: "blob-1", base }, "session-1") };
  },
  "the start of a comparison": (answer: () => Promise<unknown>) => {
    const send = vi.fn(answer);
    return { send, run: () => restoreComparisonStart(stubClient({ restoreProjectSourceComparison: send }), "p1",
      { ...file, comparison: { kind: "effect", effect_id: "effect-1" }, base }, "session-1") };
  },
};

describe.each(Object.entries(restores))("restoring %s", (_name, restore) => {
  it.each<[string, { state: string; sha256?: string }, SourceTip]>([
    ["content", { state: "content", sha256: "restored-sha" }, { state: "content", sha256: "restored-sha" }],
    ["no file", { state: "absent" }, { state: "absent" }],
  ])("to %s states what the person saw and is undone through the replaced version", async (_state, response, undoBase) => {
    const { send, run } = restore(async () => ({
      ...response, previous_version_id: "version-replaced", file_id: "file-a", root_id: "r1", path: "src/a.ts", changed: true,
    }));
    const result = await run();
    expect(send.mock.calls[0]).toContainEqual(expect.objectContaining({ root_id: "r1", path: "src/a.ts", base }));
    expect(send.mock.calls[0]?.at(-1)).toBe("session-1");
    expect(result).toMatchObject({
      ok: true, undo: { ...file, versionId: "version-replaced", fileId: "file-a", base: undoBase },
    });
  });

  it.each([[409, "source_write_conflict"], [404, "source_not_found"]] as const)("reports a file that changed since (%i)", async (status, code) => {
    const { run } = restore(async () => { throw new LycaonApiError("Changed", status, code); });
    expect(await run()).toEqual({ ok: false, conflict: true });
  });

  it("says why the host kept the file as it is", async () => {
    const { run } = restore(async () => { throw new LycaonApiError("Exact content is unavailable", 422, "source_version_unavailable"); });
    expect(await run()).toEqual({ ok: false, conflict: false, error: "Exact content is unavailable" });
  });
});

describe("writing a file", () => {
  it("maps 409 to conflict without blind retry", async () => {
    const replaceProjectSource = vi.fn().mockRejectedValue(new LycaonApiError("Conflict", 409, "source_mutation_diverged"));
    const res = await writeFileContent(stubClient({ replaceProjectSource }), "p1", {
      rootId: "r1", path: "a.ts", content: "x\n", encoding: "utf-8", baseSha256: "old",
    });
    expect(res).toEqual({ ok: false, conflict: true });
    expect(replaceProjectSource).toHaveBeenCalledTimes(1);
  });
});
