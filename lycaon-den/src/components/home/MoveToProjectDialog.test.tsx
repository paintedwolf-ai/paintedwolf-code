import { assertNamedControl } from "../../test/controls.ts";
import { describe, expect, it, vi } from "vitest";
import { render, fireEvent, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { MoveToProjectDialog } from "./MoveToProjectDialog.tsx";
import { registerFocusRegion, releaseFocusRegion } from "../../shortcuts/focus-region.ts";

describe("MoveToProjectDialog", () => {
  it("submits the chosen folder and git toggle", async () => {
    const onSubmit = vi.fn();
    const onPickFolder = vi.fn().mockResolvedValue("/code/budget");
    const { getByTestId } = render(() => (
      <MoveToProjectDialog
        open
        onPickFolder={onPickFolder}
        onSubmit={onSubmit}
        onClose={vi.fn()}
      />
    ));

    // Submit is disabled until a folder is chosen.
    expect((getByTestId("move-project-submit") as HTMLButtonElement).disabled).toBe(true);

    fireEvent.click(getByTestId("move-project-choose"));
    await waitFor(() =>
      expect(getByTestId("move-project-folder").textContent).toContain("/code/budget"),
    );

    fireEvent.click(getByTestId("move-project-submit"));
    expect(onSubmit).toHaveBeenCalledWith({ rootPath: "/code/budget", initGit: true });
  });

  it("renders a server error", () => {
    const { getByTestId } = render(() => (
      <MoveToProjectDialog
        open
        error="the folder must be empty"
        onPickFolder={vi.fn()}
        onSubmit={vi.fn()}
        onClose={vi.fn()}
      />
    ));
    expect(getByTestId("move-project-error").textContent).toContain("must be empty");
  });

  it("controls Escape while the modal is open", () => {
    const onClose = vi.fn();
    const { getByTestId } = render(() => (
      <MoveToProjectDialog
        open
        onPickFolder={vi.fn()}
        onSubmit={vi.fn()}
        onClose={onClose}
      />
    ));
    fireEvent.keyDown(getByTestId("move-project-dialog"), { key: "Escape" });
    expect(onClose).toHaveBeenCalledOnce();
  });

  it("returns focus to the chat composer when the opener left with the draft", async () => {
    const composer = document.createElement("textarea");
    const opener = document.createElement("button");
    document.body.append(composer, opener);
    const claim = {};
    registerFocusRegion("composer", composer, claim);
    opener.focus();
    const [open, setOpen] = createSignal(true);
    const view = render(() => (
      <MoveToProjectDialog open={open()} onPickFolder={vi.fn()} onSubmit={vi.fn()} onClose={() => setOpen(false)} />
    ));
    try {
      await waitFor(() => expect(view.getByTestId("move-project-dialog").contains(document.activeElement)).toBe(true));
      opener.remove();
      fireEvent.click(assertNamedControl(view.getByTestId("cancel"), "button"));
      await waitFor(() => expect(document.activeElement).toBe(composer));
    } finally {
      view.unmount();
      releaseFocusRegion("composer", claim);
      composer.remove();
    }
  });

  it("preserves a trailing space in the picked destination folder", async () => {
    const onSubmit = vi.fn();
    const onPickFolder = vi.fn().mockResolvedValue("/code/work ");
    const { getByTestId } = render(() => (
      <MoveToProjectDialog
        open
        onPickFolder={onPickFolder}
        onSubmit={onSubmit}
        onClose={vi.fn()}
      />
    ));

    fireEvent.click(getByTestId("move-project-choose"));
    await waitFor(() =>
      expect((getByTestId("move-project-submit") as HTMLButtonElement).disabled).toBe(false),
    );
    fireEvent.click(getByTestId("move-project-submit"));
    expect(onSubmit).toHaveBeenCalledWith({ rootPath: "/code/work ", initGit: true });
  });

  it("resets folder and git option on dismissal and reopen", async () => {
    const onSubmit = vi.fn();
    const onPickFolder = vi.fn().mockResolvedValue("/tmp/folder-a");
    const [open, setOpen] = createSignal(true);
    const view = render(() => (
      <MoveToProjectDialog
        open={open()}
        onPickFolder={onPickFolder}
        onSubmit={onSubmit}
        onClose={() => setOpen(false)}
      />
    ));

    fireEvent.click(view.getByTestId("move-project-choose"));
    await waitFor(() =>
      expect(view.getByTestId("move-project-folder").textContent).toContain("/tmp/folder-a"),
    );
    const gitToggle = view.getByTestId("move-project-init-git") as HTMLInputElement;
    fireEvent.click(gitToggle);
    flush();
    expect(gitToggle.checked).toBe(false);

    // Dismiss and reopen for a new move flow: previous choices must not leak.
    fireEvent.click(view.getByTestId("cancel"));
    flush();
    expect(view.queryByTestId("move-project-dialog")).toBeNull();

    setOpen(true);
    flush();
    expect(view.getByTestId("move-project-folder").textContent).not.toContain("/tmp/folder-a");
    expect((view.getByTestId("move-project-init-git") as HTMLInputElement).checked).toBe(true);
    expect((view.getByTestId("move-project-submit") as HTMLButtonElement).disabled).toBe(true);
    expect(onSubmit).not.toHaveBeenCalled();
  });

  it("ignores in-flight picker completions across dismissal and reopen without clearing the new picker state", async () => {
    let resolveFirst!: (value: string | null) => void;
    let resolveSecond!: (value: string | null) => void;
    const onPickFolder = vi.fn<() => Promise<string | null>>()
      .mockReturnValueOnce(new Promise((resolve) => { resolveFirst = resolve; }))
      .mockReturnValueOnce(new Promise((resolve) => { resolveSecond = resolve; }));
    const onSubmit = vi.fn();
    const [open, setOpen] = createSignal(true);
    const view = render(() => (
      <MoveToProjectDialog
        open={open()}
        onPickFolder={onPickFolder}
        onSubmit={onSubmit}
        onClose={() => setOpen(false)}
      />
    ));

    // Start picker on first open, then dismiss and reopen while still pending.
    fireEvent.click(view.getByTestId("move-project-choose"));
    flush();
    expect((view.getByTestId("move-project-choose") as HTMLButtonElement).disabled).toBe(true);

    setOpen(false);
    flush();
    setOpen(true);
    flush();

    // New open has Choose enabled and starts a second picker.
    const chooseBtn = view.getByTestId("move-project-choose") as HTMLButtonElement;
    expect(chooseBtn.disabled).toBe(false);
    fireEvent.click(chooseBtn);
    flush();
    expect(chooseBtn.disabled).toBe(true);

    // Stale first picker settles: must not populate folder or clear second picker's pending state.
    resolveFirst("/tmp/stale-from-first");
    await Promise.resolve();
    await Promise.resolve();
    expect(view.getByTestId("move-project-folder").textContent).not.toContain("/tmp/stale-from-first");
    expect((view.getByTestId("move-project-choose") as HTMLButtonElement).disabled).toBe(true);
    expect((view.getByTestId("move-project-submit") as HTMLButtonElement).disabled).toBe(true);

    // Second picker settles cleanly and enables submit.
    resolveSecond("/tmp/fresh-from-second");
    await waitFor(() =>
      expect(view.getByTestId("move-project-folder").textContent).toContain("/tmp/fresh-from-second"),
    );
    expect((view.getByTestId("move-project-choose") as HTMLButtonElement).disabled).toBe(false);
    fireEvent.click(view.getByTestId("move-project-submit"));
    expect(onSubmit).toHaveBeenCalledWith({ rootPath: "/tmp/fresh-from-second", initGit: true });
  });
});
