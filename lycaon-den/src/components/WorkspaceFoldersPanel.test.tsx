import { flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { render, fireEvent, screen, waitFor } from "@solidjs/testing-library";
import { WorkspaceFoldersPanel } from "./WorkspaceFoldersPanel.tsx";
import type { ProjectRoot } from "../api/types.ts";

const roots: ProjectRoot[] = [
  {
    id: "root-a",
    path: "/tmp/a",
    label: "a",
    is_primary: true,
    added_at: "2025-01-01T00:00:00Z",
    kind: "attached",
  },
  {
    id: "root-b",
    path: "/tmp/b",
    label: "b",
    is_primary: false,
    added_at: "2025-01-01T00:00:00Z",
    kind: "attached",
  },
];

describe("WorkspaceFoldersPanel", () => {
  it("shows the same folder controls for each attached root", () => {
    const withHome: ProjectRoot[] = [
      ...roots,
      {
        id: "root-home",
        path: "/home/person",
        label: "person",
        is_primary: false,
        added_at: "2025-01-01T00:00:00Z",
        kind: "attached",
      },
    ];
    const { getByTestId } = render(() => (
      <WorkspaceFoldersPanel
        open
        projectId="proj-1"
        roots={withHome}
        onClose={() => undefined}
        onAttach={vi.fn()}
        onDetach={vi.fn()}
        onSetPrimary={vi.fn()}
        onRenameLabel={vi.fn()}
      />
    ));
    // The folders panel is a modal dialog named by its own heading.
    const panel = getByTestId("workspace-folders-panel");
    expect(panel.getAttribute("role")).toBe("dialog");
    expect(panel.getAttribute("aria-modal")).toBe("true");
    expect(panel.querySelector(`#${panel.getAttribute("aria-labelledby")}`)).not.toBeNull();
    expect(getByTestId("workspace-folder-set-main-root-home").hasAttribute("disabled")).toBe(false);
    expect(getByTestId("workspace-folder-remove-root-home").hasAttribute("disabled")).toBe(false);
  });

  it("calls detachProjectRoot after remove confirm", async () => {
    const onDetach = vi.fn().mockResolvedValue(undefined);
    const { getByTestId } = render(() => (
      <WorkspaceFoldersPanel
        open
        projectId="proj-1"
        roots={roots}
        onClose={() => undefined}
        onAttach={vi.fn()}
        onDetach={onDetach}
        onSetPrimary={vi.fn()}
        onRenameLabel={vi.fn()}
      />
    ));

    flush(() => fireEvent.click(getByTestId("workspace-folder-remove-root-b")));
    flush(() => fireEvent.click(getByTestId("workspace-folder-remove-confirm-root-b")));

    await waitFor(() => {
      expect(onDetach).toHaveBeenCalledWith("root-b");
    });
  });

  it("calls patch primary for set main folder", async () => {
    const onSetPrimary = vi.fn().mockResolvedValue(undefined);
    const { getByTestId } = render(() => (
      <WorkspaceFoldersPanel
        open
        projectId="proj-1"
        roots={roots}
        onClose={() => undefined}
        onAttach={vi.fn()}
        onDetach={vi.fn()}
        onSetPrimary={onSetPrimary}
        onRenameLabel={vi.fn()}
      />
    ));

    fireEvent.click(getByTestId("workspace-folder-set-main-root-b"));

    await waitFor(() => {
      expect(onSetPrimary).toHaveBeenCalledWith("root-b");
    });
  });

  it("commits root label rename via shared inline field", async () => {
    const onRenameLabel = vi.fn().mockResolvedValue(undefined);
    const { getByTestId } = render(() => (
      <WorkspaceFoldersPanel
        open
        projectId="proj-1"
        roots={roots}
        onClose={() => undefined}
        onAttach={vi.fn()}
        onDetach={vi.fn()}
        onSetPrimary={vi.fn()}
        onRenameLabel={onRenameLabel}
      />
    ));

    flush(() => fireEvent.click(getByTestId("project-root-rename-trigger-root-b")));
    const input = getByTestId("project-root-rename-input");
    fireEvent.input(input, { target: { value: "docs" } });
    fireEvent.keyDown(input, { key: "Enter" });

    await waitFor(() => {
      expect(onRenameLabel).toHaveBeenCalledWith("root-b", "docs");
    });
  });

  it("rejects empty root label rename without calling onRenameLabel", async () => {
    const onRenameLabel = vi.fn().mockResolvedValue(undefined);
    const { getByTestId, queryByTestId } = render(() => (
      <WorkspaceFoldersPanel
        open
        projectId="proj-1"
        roots={roots}
        onClose={() => undefined}
        onAttach={vi.fn()}
        onDetach={vi.fn()}
        onSetPrimary={vi.fn()}
        onRenameLabel={onRenameLabel}
      />
    ));

    flush(() => fireEvent.click(getByTestId("project-root-rename-trigger-root-a")));
    const input = getByTestId("project-root-rename-input");
    fireEvent.input(input, { target: { value: "   " } });
    fireEvent.keyDown(input, { key: "Enter" });

    await waitFor(() => {
      expect(queryByTestId("project-root-rename-input")).toBeNull();
    });
    expect(onRenameLabel).not.toHaveBeenCalled();
    expect(getByTestId("project-root-rename-trigger-root-a").textContent).toBe(
      "a",
    );
  });

  it("opens Reveal + Copy path context menu on folder rows", () => {
    const { getByTestId } = render(() => (
      <WorkspaceFoldersPanel
        open
        projectId="proj-1"
        roots={roots}
        onClose={() => undefined}
        onAttach={vi.fn()}
        onDetach={vi.fn()}
        onSetPrimary={vi.fn()}
        onRenameLabel={vi.fn()}
      />
    ));

    flush(() => fireEvent.contextMenu(getByTestId("workspace-folder-row-root-a")));
    expect(screen.getByTestId("context-menu")).toBeTruthy();
    expect(screen.getByTestId("project-root-menu-rename-root-a")).toBeTruthy();
    expect(screen.getByTestId("open-in-menu")).toBeTruthy();
    expect(screen.getByTestId("path-menu-copy-path")).toBeTruthy();
    flush(() => fireEvent.click(screen.getByTestId("project-root-menu-remove-root-a")));
  });
});
