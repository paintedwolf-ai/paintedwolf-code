// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { expect, it, onTestFinished } from "vitest";
import { projectFilesState } from "../documents/files-buffer-state.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
import { briefingSelectionForBuffer } from "../components/file-briefing-target.ts";
import { createFilesReviewNavigation } from "./files-review-navigation.ts";

it("opens a summary line in the summarized tab's own checkout", () => {
  resetProjectFilesForTests();
  onTestFinished(resetProjectFilesForTests);
  const file = { rootId: "root", rootLabel: "repo", path: "main.ts", intent: "permanent" as const };
  openFilesBuffer("project", { ...file, branchId: "" });
  const linked = openFilesBuffer("project", { ...file, branchId: "worktree:wt-b", worktreeId: "wt-b" });
  const state = () => projectFilesState("project");
  const active = () => state().byKey[linked] ?? null;
  const { target } = briefingSelectionForBuffer({ ...active()!, loading: false }, null, "session");
  const navigation = createRoot((dispose) => {
    onTestFinished(dispose);
    return createFilesReviewNavigation({
      projectId: () => "project",
      activeBuffer: active,
      versionForBuffer: () => null,
      walkPresentation: () => null,
    } as unknown as Parameters<typeof createFilesReviewNavigation>[0]);
  });
  navigation.openFileSummaryLocation(target!, 7);
  expect(state().activeKey).toBe(linked);
  expect(state().order).toHaveLength(2);
  expect(state().byKey[linked]!.revealLine).toBe(7);
});
