import { afterEach, describe, expect, it } from "vitest";
import type { ProjectTrustReview, TrustFileChange } from "../../api/types.ts";
import { clearFilesStoresForTests, projectFilesState } from "../../files/documents/files-buffer-state.ts";
import { openTrustChange, trustChangeVersion } from "./trust-review-navigation.ts";

const file: TrustFileChange = { id: "file", root_id: "root", root_label: "Root", path: "AGENTS.md", surface_ids: ["agents_md"], kind: "modified", before: "old\r\n", after: "new\r\n" };

afterEach(clearFilesStoresForTests);

describe("trust review comparison", () => {
  it("shows the captured comparison with normalized editor lines", () => {
    expect(trustChangeVersion(file)).toMatchObject({ initialComparison: "before", sizeBytes: 5,
op: "write", source: { kind: "text", before: "old\n", after: "new\n" } });
  });
  it("preserves an empty file's addition and removal identities", () => {
    expect(trustChangeVersion({ ...file, kind: "added", before: "", after: "" })).toMatchObject({ op: "create", beforeAvailability: "absent", availability: "available" });
    expect(trustChangeVersion({ ...file, kind: "removed", before: "", after: "" })).toMatchObject({ op: "delete", beforeAvailability: "available", availability: "absent" });
  });
  it("opens distinct permanent Files buffers across two roots and successive review IDs without clobbering", () => {
    const rootAChange: TrustFileChange = {
      id: "chg-shared",
      root_id: "root-a",
      root_label: "Root A",
      path: "AGENTS.md",
      surface_ids: ["agents_md"],
      kind: "modified",
      before: "root-a v1",
      after: "root-a v2",
    };
    const rootBChange: TrustFileChange = {
      id: "chg-shared",
      root_id: "root-b",
      root_label: "Root B",
      path: "AGENTS.md",
      surface_ids: ["agents_md"],
      kind: "modified",
      before: "root-b v1",
      after: "root-b v2",
    };
    const rootARemoval: TrustFileChange = {
      id: "chg-shared",
      root_id: "root-a",
      root_label: "Root A",
      path: "AGENTS.md",
      surface_ids: ["agents_md"],
      kind: "removed",
      before: "root-a v2",
      after: "",
    };
    const review1: ProjectTrustReview = { id: "review-1", project_id: "project-1", changes: [rootAChange, rootBChange] };
    const review2: ProjectTrustReview = { id: "review-2", project_id: "project-1", changes: [rootARemoval] };

    openTrustChange(review1, rootAChange);
    const keyA1 = projectFilesState("project-1").activeKey!;
    openTrustChange(review1, rootBChange);
    const keyB1 = projectFilesState("project-1").activeKey!;
    openTrustChange(review2, rootARemoval);
    const keyA2 = projectFilesState("project-1").activeKey!;

    expect(new Set([keyA1, keyB1, keyA2]).size).toBe(3);
    const state = projectFilesState("project-1");
    expect(state.byKey[keyA1]?.preview).toBe(false);
    expect(state.byKey[keyA1]?.diffPreview?.version.source).toMatchObject({ kind: "text", before: "root-a v1", after: "root-a v2" });
    expect(state.byKey[keyB1]?.diffPreview?.version.source).toMatchObject({ kind: "text", before: "root-b v1", after: "root-b v2" });
    expect(state.byKey[keyA2]?.diffPreview?.version.source).toMatchObject({ kind: "text", before: "root-a v2" });
    expect(state.byKey[keyA2]?.diffPreview?.version.availability).toBe("absent");

    openTrustChange(review1, rootAChange);
    expect(projectFilesState("project-1").activeKey).toBe(keyA1);
    expect(Object.keys(projectFilesState("project-1").byKey)).toHaveLength(3);
  });
});
