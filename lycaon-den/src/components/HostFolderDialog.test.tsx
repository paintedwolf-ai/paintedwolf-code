import { flush } from "solid-js";
import { assertNamedControl } from "../test/controls.ts";
import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { afterEach, describe, expect, it } from "vitest";
import { requestHostFolder } from "../platform/files/host-folder-dialog.ts";
import { HostFolderDialog } from "./HostFolderDialog.tsx";

afterEach(cleanup);

describe("host folder entry", () => {
  it("requires a path and preserves spaces and Unicode inside it", async () => {
    render(() => <HostFolderDialog />);
    const pending = requestHostFolder();
    const dialog = assertNamedControl(await screen.findByTestId("host-folder-dialog"), "dialog");
    const submit = assertNamedControl(screen.getByTestId("choose-folder"), "button");
    expect(submit.hasAttribute("disabled")).toBe(true);
    fireEvent.input(assertNamedControl(screen.getByTestId("host-folder-path-input"), "textbox"), { target: { value: "/host/café notes" } });
    flush();
    expect(submit.hasAttribute("disabled")).toBe(false);
    fireEvent.submit(dialog);
    await expect(pending).resolves.toBe("/host/café notes");
    flush();
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it.each(["button", "escape", "backdrop"])("cancels through %s without returning a path", async (action) => {
    render(() => <HostFolderDialog />);
    const pending = requestHostFolder();
    const dialog = assertNamedControl(await screen.findByTestId("host-folder-dialog"), "dialog");
    if (action === "button") fireEvent.click(assertNamedControl(screen.getByTestId("cancel"), "button"));
    else if (action === "escape") fireEvent.keyDown(dialog, { key: "Escape" });
    else {
      const backdrop = dialog.parentElement;
      if (!backdrop) throw new Error("Folder dialog has no backdrop");
      fireEvent.click(backdrop);
    }
    await expect(pending).resolves.toBeNull();
  });

  it("settles each queued request exactly once with its own entered path", async () => {
    render(() => <HostFolderDialog />);
    const first = requestHostFolder();
    const second = requestHostFolder();
    const third = requestHostFolder();
    const dialog = await screen.findByRole("dialog");
    const pathInput = () =>
      assertNamedControl(screen.getByTestId("host-folder-path-input"), "textbox") as HTMLInputElement;
    fireEvent.input(pathInput(), { target: { value: "/first" } });
    fireEvent.submit(dialog);
    await expect(first).resolves.toBe("/first");
    flush();
    expect(pathInput().value).toBe("");
    fireEvent.click(assertNamedControl(screen.getByTestId("cancel"), "button"));
    await expect(second).resolves.toBeNull();
    fireEvent.input(pathInput(), { target: { value: "/third" } });
    fireEvent.submit(dialog);
    await expect(third).resolves.toBe("/third");
    flush();
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("settles all pending requests on disposal and refuses requests without a presenter", async () => {
    const { unmount } = render(() => <HostFolderDialog />);
    const pending = Array.from({ length: 12 }, () => requestHostFolder());
    unmount();
    await expect(Promise.all(pending)).resolves.toEqual(Array.from({ length: 12 }, () => null));
    await expect(requestHostFolder()).rejects.toThrow("folder picker is not ready");
  });

  it("hands on exact folder names including trailing spaces beside a neighbour", async () => {
    render(() => <HostFolderDialog />);
    const first = requestHostFolder();
    const second = requestHostFolder();
    const dialog = assertNamedControl(await screen.findByTestId("host-folder-dialog"), "dialog");
    const pathInput = () =>
      assertNamedControl(screen.getByTestId("host-folder-path-input"), "textbox") as HTMLInputElement;
    const submit = () => assertNamedControl(screen.getByTestId("choose-folder"), "button");

    fireEvent.input(pathInput(), { target: { value: "   " } });
    flush();
    expect(submit().hasAttribute("disabled")).toBe(true);
    // Direct form submission on whitespace-only input must stay open without settling.
    fireEvent.submit(dialog);
    flush();
    expect(screen.getByTestId("host-folder-dialog")).toBeTruthy();

    fireEvent.input(pathInput(), { target: { value: "/host/work" } });
    flush();
    fireEvent.submit(dialog);
    await expect(first).resolves.toBe("/host/work");

    fireEvent.input(pathInput(), { target: { value: "/host/work " } });
    flush();
    fireEvent.submit(dialog);
    await expect(second).resolves.toBe("/host/work ");
  });
});
