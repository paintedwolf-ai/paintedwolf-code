import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { CloneRepoDialog } from "./CloneRepoDialog.tsx";

describe("CloneRepoDialog", () => {
  it("requires a URL and selected folder, trims the URL, and keeps the picked folder exact", async () => {
    const onPickParent = vi.fn<() => Promise<string | null>>()
      .mockResolvedValueOnce(null)
      .mockResolvedValueOnce(" /projects ");
    const onSubmit = vi.fn();
    render(() => (
      <CloneRepoDialog open onPickParent={onPickParent} onSubmit={onSubmit} onClose={vi.fn()} />
    ));

    const url = screen.getByLabelText("Repository URL");
    const choose = screen.getByRole("button", { name: "Choose…" });
    const submit = screen.getByTestId<HTMLButtonElement>("clone-repo-submit");
    expect(submit.disabled).toBe(true);
    flush(() => fireEvent.input(url, { target: { value: " https://example.com/repo.git " } }));
    expect(submit.disabled).toBe(true);
    fireEvent.click(choose);
    await waitFor(() => expect(onPickParent).toHaveBeenCalledOnce());
    expect(screen.getByTestId("clone-repo-parent").textContent).toBe("No folder chosen");
    expect(submit.disabled).toBe(true);

    fireEvent.click(choose);
    await waitFor(() => expect(submit.disabled).toBe(false));
    expect(screen.getByTestId("clone-repo-parent").textContent).toContain("/projects");
    fireEvent.click(submit);
    expect(onSubmit).toHaveBeenCalledExactlyOnceWith({
      url: "https://example.com/repo.git",
      parentDir: " /projects ",
    });
  });

  it("blocks dismissal while cloning and restores it when the error is shown", () => {
    const onClose = vi.fn();
    const [busy, setBusy] = createSignal(true);
    render(() => (
      <CloneRepoDialog open busy={busy()} error={busy() ? null : "Repository unavailable"}
        onPickParent={vi.fn()} onSubmit={vi.fn()} onClose={onClose} />
    ));

    const dialog = screen.getByRole("dialog", { name: "Clone a repo" });
    const backdrop = dialog.parentElement!;
    expect(screen.getByTestId("clone-repo-submit").textContent).toBe("Cloning…");
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    fireEvent.click(backdrop);
    fireEvent.keyDown(dialog, { key: "Escape" });
    expect(onClose).not.toHaveBeenCalled();

    flush(() => setBusy(false));
    expect(screen.getByTestId("clone-repo-error").textContent).toBe("Repository unavailable");
    fireEvent.click(dialog);
    expect(onClose).not.toHaveBeenCalled();
    fireEvent.click(backdrop);
    expect(onClose).toHaveBeenCalledOnce();
  });

  it("preserves a trailing space in the picked parent folder", async () => {
    const onPickParent = vi.fn<() => Promise<string | null>>().mockResolvedValueOnce("/projects/work ");
    const onSubmit = vi.fn();
    render(() => (
      <CloneRepoDialog open onPickParent={onPickParent} onSubmit={onSubmit} onClose={vi.fn()} />
    ));

    flush(() => fireEvent.input(screen.getByLabelText("Repository URL"), {
      target: { value: " https://example.com/repo.git " },
    }));
    fireEvent.click(screen.getByRole("button", { name: "Choose…" }));
    const submit = screen.getByTestId<HTMLButtonElement>("clone-repo-submit");
    await waitFor(() => expect(submit.disabled).toBe(false));
    fireEvent.click(submit);
    expect(onSubmit).toHaveBeenCalledExactlyOnceWith({
      url: "https://example.com/repo.git",
      parentDir: "/projects/work ",
    });
  });
});
