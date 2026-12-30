import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ProjectRoot, SourceDirListing } from "../../api/types.ts";
import { MoveSourceDialog, type MoveSourceState } from "./MoveSourceDialog.tsx";

afterEach(cleanup);

const project = "move-dialog-tests";
const root = "root-1";
const roots: ProjectRoot[] = [{
  id: root,
  label: "repo",
  path: "/repo",
  is_primary: true,
  added_at: "2026-09-01T00:00:00Z",
  kind: "attached",
}];

function listing(dir: string, dirs: string[]): SourceDirListing {
  return {
    workspace_id: "ws-1",
    root_id: root,
    dir,
    watch_complete: true,
    entries: dirs.map((name) => ({ name, is_dir: true })),
  };
}

describe("MoveSourceDialog destination coherence", () => {
  it("disables Move here after failed folder navigation and recovers when navigating via breadcrumbs", async () => {
    const browse = vi.fn(async (_rootId: string, dir: string) => {
      if (dir === "src") return listing("src", ["good", "broken"]);
      if (dir === "src/good") return listing("src/good", ["broken"]);
      if (dir === "src/good/broken") throw new Error("permission denied");
      return listing(dir, []);
    });
    const onMove = vi.fn();

    render(() => (
      <MoveSourceDialog
        projectId={project}
        state={{ rootId: root, path: "src/app.ts", isDir: false }}
        roots={roots}
        browse={browse}
        busy={false}
        error={null}
        onCancel={vi.fn()}
        onMove={onMove}
      />
    ));

    await waitFor(() => expect(screen.getAllByTestId("files-move-folder")).toHaveLength(2));
    fireEvent.click(screen.getByText("good"));
    await waitFor(() => expect(screen.getByText("Destination: @repo/src/good")).toBeTruthy());
    const confirm = screen.getByTestId("files-move-confirm") as HTMLButtonElement;
    expect(confirm.disabled).toBe(false);

    // Failed navigation into broken folder must disable Move here and refuse submission.
    fireEvent.click(screen.getByText("broken"));
    await waitFor(() => expect(browse).toHaveBeenCalledWith(root, "src/good/broken"));
    await waitFor(() => expect(confirm.disabled).toBe(true));
    fireEvent.click(confirm);
    expect(onMove).not.toHaveBeenCalled();

    // Navigating back to @repo/src/good via breadcrumb recovers and submits the loaded directory.
    fireEvent.click(screen.getByRole("button", { name: "good" }));
    await waitFor(() => expect(confirm.disabled).toBe(false));
    fireEvent.click(confirm);
    expect(onMove).toHaveBeenCalledExactlyOnceWith("src/good");
  });

  it("keeps Move here disabled when failed navigation starts from the original parent", async () => {
    const browse = vi.fn(async (_rootId: string, dir: string) => {
      if (dir === "src") return listing("src", ["broken"]);
      throw new Error("listing failed");
    });
    const onMove = vi.fn();

    render(() => (
      <MoveSourceDialog
        projectId={project}
        state={{ rootId: root, path: "src/app.ts", isDir: false }}
        roots={roots}
        browse={browse}
        busy={false}
        error={null}
        onCancel={vi.fn()}
        onMove={onMove}
      />
    ));

    await waitFor(() => expect(screen.getByText("broken")).toBeTruthy());
    const confirm = screen.getByTestId("files-move-confirm") as HTMLButtonElement;
    expect(confirm.disabled).toBe(true);

    fireEvent.click(screen.getByText("broken"));
    await waitFor(() => expect(browse).toHaveBeenCalledWith(root, "src/broken"));
    await Promise.resolve();
    expect(confirm.disabled).toBe(true);
    fireEvent.click(confirm);
    expect(onMove).not.toHaveBeenCalled();
  });

  it("disables Move here while switching the source subject until the new listing loads", async () => {
    let resolveDocs!: (value: SourceDirListing) => void;
    const browse = vi.fn((_rootId: string, dir: string) => {
      if (dir === "src") return Promise.resolve(listing("src", ["good"]));
      if (dir === "src/good") return Promise.resolve(listing("src/good", []));
      if (dir === "docs") {
        return new Promise<SourceDirListing>((resolve) => { resolveDocs = resolve; });
      }
      return Promise.resolve(listing(dir, []));
    });
    const onMove = vi.fn();
    const [state, setState] = createSignal<MoveSourceState | null>({
      rootId: root,
      path: "src/app.ts",
      isDir: false,
    });

    render(() => (
      <MoveSourceDialog
        projectId={project}
        state={state()}
        roots={roots}
        browse={browse}
        busy={false}
        error={null}
        onCancel={vi.fn()}
        onMove={onMove}
      />
    ));

    await waitFor(() => expect(screen.getByText("good")).toBeTruthy());
    fireEvent.click(screen.getByText("good"));
    const confirm = screen.getByTestId("files-move-confirm") as HTMLButtonElement;
    await waitFor(() => expect(confirm.disabled).toBe(false));

    // Switch dialog source to docs/readme.md while docs listing is still pending.
    setState({ rootId: root, path: "docs/readme.md", isDir: false });
    flush();
    const switchedConfirm = screen.getByTestId("files-move-confirm") as HTMLButtonElement;
    expect(switchedConfirm.disabled).toBe(true);
    fireEvent.click(switchedConfirm);
    expect(onMove).not.toHaveBeenCalled();

    await waitFor(() => expect(browse).toHaveBeenCalledWith(root, "docs"));
    resolveDocs(listing("docs", []));
    await waitFor(() => expect(screen.getByText("Destination: @repo/docs")).toBeTruthy());
    expect((screen.getByTestId("files-move-confirm") as HTMLButtonElement).disabled).toBe(true); // original parent of docs/readme.md
  });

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
