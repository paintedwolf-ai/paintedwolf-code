import { cleanup, render, screen } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import { MoveSourceDialog } from "./MoveSourceDialog.tsx";

vi.mock("../../platform/runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/runtime.ts")>()),
  tauriPlatform: () => "macos",
  usesCustomWindowChrome: () => true,
  tauriDragRegionProps: () => ({ "data-tauri-drag-region": "" }),
}));

afterEach(cleanup);

describe("MoveSourceDialog", () => {
  it("quotes filenames and folder names with leading or trailing spaces", async () => {
    const browse = vi.fn(async () => ({
      workspace_id: "ws-1",
      root_id: "r1",
      dir: ".",
      watch_complete: true,
      entries: [
        { name: " ", is_dir: true },
        { name: "sub", is_dir: true },
      ],
    }));

    render(() => (
      <MoveSourceDialog
        projectId="proj-1"
        state={{ rootId: "r1", path: " z", isDir: false }}
        roots={[{ id: "r1", path: "/repo", label: "repo", is_primary: true, added_at: "2026-01-01T00:00:00Z", kind: "attached" }]}
        browse={browse}
        busy={false}
        error={null}
        onCancel={() => {}}
        onMove={() => {}}
      />
    ));

    expect(screen.getByRole("heading").textContent).toBe("Move “ z”");
    const folders = await screen.findAllByTestId("files-move-folder");
    expect(folders.map((el) => el.querySelector(".den-dialog__row-title")?.textContent)).toEqual([
      "“ ”",
      "sub",
    ]);
  });
});
