// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { beforeEach, expect, it, onTestFinished, vi } from "vitest";
import type { Project } from "../../api/types.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { createLeftoverDraft } from "./leftover-draft.ts";

const seams = vi.hoisted(() => ({ getProject: vi.fn(), reveal: vi.fn(), report: vi.fn(), tauri: true, local: true }));
vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => ({ getProject: seams.getProject }),
  noticeReporterFor: () => ({ reportError: seams.report }),
}));
vi.mock("../../platform/connection/host-identity.ts", () => ({ hostSharesDevice: () => seams.local }));
vi.mock("../../platform/runtime.ts", async (original) => ({
  ...(await original<typeof import("../../platform/runtime.ts")>()), isTauriRuntime: () => seams.tauri,
}));
vi.mock("../../platform/files/reveal-in-file-manager.ts", () => ({ revealTypedPathInFileManager: seams.reveal }));

const path = "/drafts/p1";
const kept: Project = { ...wireProject("/site", "p1"), leftover_draft_path: path };
const { leftover_draft_path: _, ...cleared } = kept;

function mount(project: Project) {
  const [active, setActive] = createSignal<Project>(project);
  const leftover = createRoot((dispose) => {
    onTestFinished(dispose);
    return createLeftoverDraft({
      activeProject: active,
      projects: { upsert: (next: Project) => { setActive(next); flush(); } } as never,
    });
  });
  return { active, leftover };
}

beforeEach(() => {
  vi.clearAllMocks();
  seams.tauri = seams.local = true;
});

it("rereads a project with a leftover folder when the window regains focus, and only that", async () => {
  seams.getProject.mockResolvedValue(cleared);
  const { active } = mount(kept);
  window.dispatchEvent(new Event("focus"));
  await vi.waitFor(() => expect(active().leftover_draft_path).toBeUndefined());
  window.dispatchEvent(new Event("focus"));
  expect(seams.getProject).toHaveBeenCalledOnce();
});

it("reports a folder that cannot be shown only while it is still there", async () => {
  seams.reveal.mockResolvedValue({ status: "rejected", reason: "spawn_failed" });
  for (const [answer, reports] of [[kept, 1], [cleared, 0]] as const) {
    seams.report.mockClear();
    seams.getProject.mockResolvedValue(answer);
    const { leftover } = mount(kept);
    leftover.showLeftoverDraft()?.(path);
    await vi.waitFor(() => expect(seams.getProject).toHaveBeenCalled());
    await new Promise((resolve) => setTimeout(resolve));
    expect(seams.report).toHaveBeenCalledTimes(reports);
    seams.getProject.mockClear();
  }
});

it("offers to show the folder only on the device that has it", () => {
  const { leftover } = mount(kept);
  expect(leftover.showLeftoverDraft()).toBeTypeOf("function");
  seams.local = false;
  expect(leftover.showLeftoverDraft()).toBeUndefined();
  seams.local = true;
  seams.tauri = false;
  expect(leftover.showLeftoverDraft()).toBeUndefined();
});
