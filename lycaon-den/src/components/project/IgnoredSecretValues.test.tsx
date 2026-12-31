import { flush } from "solid-js";
import { assertNamedControl } from "../../test/controls.ts";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import { stubClient } from "../../test/client-fixture.ts";
import { IgnoredSecretValues } from "./IgnoredSecretValues.tsx";

const confirmDestructive = vi.fn();
vi.mock("../../platform/interaction/confirm-dialog.ts", () => ({
  confirmDestructive: (...args: unknown[]) => confirmDestructive(...args),
}));

const rule = {
  id: "fixture",
  root_id: "root",
  path: "/project/.paintedwolf/ignores.yaml",
  value: "public fixture",
  reason: "Published example",
  status: "protected",
};

const project = {
  roots: [
    { id: "root", label: "App", path: "/project" },
    { id: "root-docs", label: "Docs", path: "/project-docs" },
  ],
};

describe("ignored public values", () => {
  it("shows file declarations and protected precedence", async () => {
    const activeRule = {
      ...rule,
      id: "active-entry",
      value: "active fixture",
      reason: "Active example",
      status: "active" as const,
    };
    const client = stubClient({
      getProject: vi.fn(async () => project),
      listProjectSecretIgnores: vi.fn(async () => ({ rules: [rule, activeRule] })),
    });
    render(() => <IgnoredSecretValues client={client} projectId="project" />);
    const protectedRow = assertNamedControl(await screen.findByTestId("ignored-value-fixture"), "button");
    const activeRow = assertNamedControl(screen.getByTestId("ignored-value-active-entry"), "button");
    expect(protectedRow.textContent).toContain("Protected");
    expect(activeRow.textContent).toContain("Active");
    expect(protectedRow.textContent).not.toContain("Active");

    flush(() => fireEvent.click(protectedRow));
    expect((screen.getByTestId("ignored-value-input") as HTMLTextAreaElement).value).toBe("public fixture");
    const protectedDetailHint = document.querySelector(".den-settings-detail > p.den-settings-hint")?.textContent?.trim() ?? "";
    expect(protectedDetailHint.length).toBeGreaterThan(0);

    flush(() => fireEvent.click(screen.getByRole("button", { name: "Back to ignored values" })));
    flush(() => fireEvent.click(assertNamedControl(screen.getByTestId("ignored-value-active-entry"), "button")));
    const activeDetailHint = document.querySelector(".den-settings-detail > p.den-settings-hint")?.textContent?.trim() ?? "";
    expect(activeDetailHint.length).toBeGreaterThan(0);
    expect(protectedDetailHint).not.toBe(activeDetailHint);
  });

  it("declares a value in the chosen folder and lists what the file now holds", async () => {
    Element.prototype.scrollIntoView = vi.fn();
    const createProjectSecretIgnore = vi.fn(async () => ({
      rules: [{ ...rule, id: "added", root_id: "root-docs", value: "an-example", reason: "Vendor sample", status: "active" as const }],
    }));
    const client = stubClient({
      getProject: vi.fn(async () => project),
      listProjectSecretIgnores: vi.fn(async () => ({ rules: [] })),
      createProjectSecretIgnore,
    });
    render(() => <IgnoredSecretValues client={client} projectId="project" />);
    const add = assertNamedControl(await screen.findByTestId("add-value"), "button") as HTMLButtonElement;
    // Declarations need a folder, so adding opens once the project's folders load.
    await waitFor(() => expect(add.disabled).toBe(false));
    flush(() => fireEvent.click(add));
    flush(() => fireEvent.input(screen.getByTestId("add-value-input"), { target: { value: "an-example" } }));
    flush(() => fireEvent.input(screen.getByTestId("add-reason-input"), { target: { value: "  Vendor sample  " } }));
    flush(() => fireEvent.click(screen.getByRole("button", { name: "Folder" })));
    flush(() => fireEvent.click(screen.getByTestId("den-select-option-root-docs")));
    flush(() => fireEvent.click(assertNamedControl(screen.getByTestId("save-declaration"), "button")));

    await waitFor(() => expect(createProjectSecretIgnore).toHaveBeenCalledWith("project", {
      root_id: "root-docs",
      entry: { id: expect.any(String), value: "an-example", reason: "Vendor sample", expires_on: undefined },
    }));
    expect(createProjectSecretIgnore).toHaveBeenCalledTimes(1);
    const addedRow = await screen.findByTestId("ignored-value-added");
    expect(addedRow.textContent).toContain("Docs");
  });

  it("withdraws a declaration once the removal is confirmed", async () => {
    const deleteProjectSecretIgnore = vi.fn(async () => {});
    const client = stubClient({
      getProject: vi.fn(async () => project),
      listProjectSecretIgnores: vi.fn(async () => ({ rules: [rule] })),
      deleteProjectSecretIgnore,
    });
    render(() => <IgnoredSecretValues client={client} projectId="project" />);
    const row = assertNamedControl(await screen.findByTestId("ignored-value-fixture"), "button");
    flush(() => fireEvent.click(row));

    confirmDestructive.mockResolvedValueOnce(false);
    flush(() => fireEvent.click(assertNamedControl(screen.getByTestId("remove-declaration"), "button")));
    await waitFor(() => expect(confirmDestructive).toHaveBeenCalledTimes(1));
    expect(deleteProjectSecretIgnore).not.toHaveBeenCalled();

    confirmDestructive.mockResolvedValueOnce(true);
    flush(() => fireEvent.click(assertNamedControl(screen.getByTestId("remove-declaration"), "button")));
    await waitFor(() => expect(deleteProjectSecretIgnore).toHaveBeenCalledWith("project", "fixture", "root"));
    expect(await screen.findByTestId("ignored-values-empty")).toBeTruthy();
  });
});
