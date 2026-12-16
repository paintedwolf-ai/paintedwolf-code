import { afterEach, expect, it } from "vitest";
import { clearFilesStoresForTests, projectFilesState } from "./files-buffer-state.ts";
import { closeFilesBuffer, openFilesBuffer } from "./project-files-buffer-lifecycle.ts";
import { filesTabNames } from "../tabs/files-tab-names.ts";
import { closedEntryFromBuffer, popClosedBuffer, resetClosedBufferRingForTests } from "../tabs/closed-buffer-ring.ts";
import { rememberClosedBufferForProject } from "../editor/editor-session-fidelity.ts";

afterEach(() => {
  clearFilesStoresForTests();
  resetClosedBufferRingForTests();
});

it("keeps live and recorded sources distinct under any opening order", () => {
  const address = { rootId: "root", rootLabel: "Root", path: "src/file", intent: "permanent" } as const;
  const inputs = [
    {},
    { jobId: "trust:review:change" },
    { workspaceKey: "ws-1", workerLabel: "Reviewer" },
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
    expect(buffers.map(buffer => buffer.source)).toEqual([undefined, "worker_job", "worker_job", "trust_change", "git_preview", "git_preview"]);
    expect(buffers.map(buffer => buffer.jobId)).toEqual([undefined, inputs[1].jobId, undefined, undefined, undefined, undefined]);
    const names = filesTabNames(buffers);
    expect(names.get(keys[1]!)?.qualifier).toContain(inputs[1].jobId);
    expect(names.get(keys[2]!)?.qualifier).toContain("Reviewer");
    expect(names.get(keys[3]!)?.qualifier).toContain("Trust");
    expect(names.get(keys[4]!)?.qualifier).toContain("Git preview");
  }
});

it("keeps closed snapshots out of the closed-buffer ring and reopens them cleanly alongside live buffers", async () => {
  const address = { rootId: "root", rootLabel: "Root", path: "src/file", intent: "permanent" } as const;
  const liveKey = openFilesBuffer("project", address);
  const snapshots = [
    { source: "trust_change", reviewId: "review", changeId: "change" },
    { source: "git_preview", changeId: "change", beforeCommit: "before", afterCommit: "after" },
  ] as const;
  for (const previewSource of snapshots) {
    const key = openFilesBuffer("project", { ...address, kind: "diff", previewSource });
    const snapshot = projectFilesState("project").byKey[key]!;
    expect(closedEntryFromBuffer({ key: snapshot.key, rootId: snapshot.rootId, path: snapshot.path, source: snapshot.source })).toBeNull();
    await closeFilesBuffer("project", key);
    rememberClosedBufferForProject("project", snapshot, null);
    expect(popClosedBuffer("project")).toBeNull();
    expect(projectFilesState("project").byKey[key]).toBeUndefined();
    expect(projectFilesState("project").byKey[liveKey]?.source).toBeUndefined();

    const reopenedKey = openFilesBuffer("project", { ...address, kind: "diff", previewSource });
    expect(reopenedKey).toBe(key);
    expect(projectFilesState("project").byKey[reopenedKey]?.source).toBe(previewSource.source);
    expect(projectFilesState("project").byKey[reopenedKey]?.jobId).toBeUndefined();
    expect(projectFilesState("project").byKey[liveKey]?.source).toBeUndefined();
  }
});
