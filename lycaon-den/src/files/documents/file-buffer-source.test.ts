import { afterEach, expect, it } from "vitest";
import { clearFilesStoresForTests, projectFilesState } from "./files-buffer-state.ts";
import { openFilesBuffer } from "./project-files-buffer-lifecycle.ts";
import { filesTabNames } from "../tabs/files-tab-names.ts";

afterEach(clearFilesStoresForTests);

it("keeps live and recorded sources distinct under any opening order", () => {
  const address = { rootId: "root", rootLabel: "Root", path: "src/file", intent: "permanent" } as const;
  const inputs = [
    {},
    { jobId: "trust:review:change" },
    { previewSource: { source: "trust_change", reviewId: "review", changeId: "change" } },
    { previewSource: { source: "git_preview", changeId: "change", beforeCommit: "a:b", afterCommit: "c" } },
    { previewSource: { source: "git_preview", changeId: "change", beforeCommit: "a", afterCommit: "b:c" } },
  ] as const;
  for (const first of inputs) {
    clearFilesStoresForTests();
    const open = (input: typeof inputs[number]) => openFilesBuffer("project", { ...address, ...input });
    open(first);
    const keys = inputs.map(open);
    expect(new Set(keys).size).toBe(inputs.length);
    expect(inputs.map(open)).toEqual(keys);
    const buffers = keys.map(key => projectFilesState("project").byKey[key]!);
    expect(buffers.map(buffer => buffer.source)).toEqual([undefined, "worker_job", "trust_change", "git_preview", "git_preview"]);
    expect(buffers.map(buffer => buffer.jobId)).toEqual([undefined, inputs[1].jobId, undefined, undefined, undefined]);
    const names = filesTabNames(buffers);
    expect(names.get(keys[1]!)?.qualifier).toContain(inputs[1].jobId);
  }
});
