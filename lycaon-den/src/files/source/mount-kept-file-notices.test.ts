// @vitest-environment jsdom
import { createSignal, flush } from "solid-js";
import { expect, it, vi } from "vitest";
import type { SourceWorkspace } from "../../api/types.ts";
import { createNoticeStore } from "../../notices/notice-store.ts";
import { mountKeptFileNotices } from "./mount-kept-file-notices.ts";

const workspace = (kept: SourceWorkspace["kept_files"]): SourceWorkspace => ({
  workspace_id: "ws_00000000000000000000000000000000",
  session_scoped: false,
  roots: [],
  outside_root_id: "00000000-0000-4000-8000-000000000009",
  inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 0 },
  kept_files: kept,
});

it("names kept files in their project until they are gone", async () => {
  const kept = [{ path: "/work/$&/.hidden", target_path: "/work/notes.txt" }];
  const answers = new Map([["a", workspace(kept)], ["b", workspace(undefined)]]);
  const getSourceWorkspace = vi.fn(async (projectId: string) => answers.get(projectId)!);
  const client = { getSourceWorkspace };
  const notices = createNoticeStore();
  const [project, setProject] = createSignal<string | null>("a");
  const unmount = mountKeptFileNotices({ notices, activeProjectId: project, getClient: () => client });
  try {
    flush();
    await vi.waitFor(() => expect(notices.index().get("project:a")).toHaveLength(1));
    const message = notices.index().get("project:a")![0]!.message;
    expect(message).toContain(kept[0]!.path);
    expect(message).toContain(kept[0]!.target_path);

    setProject("b");
    flush();
    await vi.waitFor(() => expect(getSourceWorkspace).toHaveBeenCalledWith("b"));
    expect(notices.index().has("project:b")).toBe(false);

    answers.set("a", workspace(undefined));
    setProject("a");
    flush();
    await vi.waitFor(() => expect(notices.index().has("project:a")).toBe(false));
  } finally {
    unmount();
  }
});
