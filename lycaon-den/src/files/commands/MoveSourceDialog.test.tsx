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
      root_id: "r1",
      dir: ".",
      entries: [
        { name: " ", is_dir: true, size_bytes: 0 },
        { name: "sub", is_dir: true, size_bytes: 0 },
      ],
    }));

    render(() => (
      <MoveSourceDialog
        projectId="proj-1"
        state={{ rootId: "r1", path: " z", isDir: false }}
        roots={[{ id: "r1", path: "/repo", label: "repo", is_primary: true }]}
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
