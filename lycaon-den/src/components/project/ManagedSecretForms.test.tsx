import { flush } from "solid-js";
import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  ManagedSecretAddForm,
  ManagedSecretEditForm,
  ManagedSecretValueForm,
} from "./ManagedSecretForms.tsx";
import { assertNamedControl } from "../../test/controls.ts";

afterEach(cleanup);

describe("managed-secret value entry", () => {
  it.each(["add", "replace", "restore"])("validates and labels the %s field before submission", (mode) => {
    const submit = vi.fn();
    render(() => mode === "add"
      ? <ManagedSecretAddForm busy={false} onCancel={() => undefined} onSubmit={submit} />
      : <ManagedSecretValueForm restoring={mode === "restore"} markedInFile={false} busy={false} onCancel={() => undefined} onSubmit={submit} />);
    if (mode === "add") {
      flush(() => fireEvent.input(screen.getByTestId("managed-secret-add-name"), { target: { value: "Local credential" } }));
      flush(() => fireEvent.input(screen.getByTestId("managed-secret-add-purpose"), { target: { value: "Disposable validation" } }));
    }
    const value = screen.getByTestId(mode === "add" ? "managed-secret-add-value" : "managed-secret-new-value");
    expect(value.tagName).toBe("INPUT");
    expect(value.getAttribute("type")).toBe("password");
    flush(() => fireEvent.click(assertNamedControl(screen.getByTestId(`${mode === "add" ? "managed-secret-add-value" : "managed-secret-new-value"}-reveal`), "button")));
    expect(value.getAttribute("type")).toBe("text");
    flush(() => fireEvent.click(assertNamedControl(screen.getByTestId(`${mode === "add" ? "managed-secret-add-value" : "managed-secret-new-value"}-reveal`), "button")));
    expect(value.getAttribute("type")).toBe("password");
    flush(() => fireEvent.input(value, { target: { value: "🐺🐺🐺" } }));
    const save = screen.getByTestId(mode === "add" ? "managed-secret-add-submit" : "managed-secret-value-submit");
    flush(() => fireEvent.click(save));
    expect(submit).not.toHaveBeenCalled();
    flush(() => fireEvent.input(value, { target: { value: " 12 " } }));
    flush(() => fireEvent.click(save));
    expect(submit).toHaveBeenCalledExactlyOnceWith(mode === "add"
      ? { name: "Local credential", purpose: "Disposable validation", value: " 12 ", agentUseEndsAt: "" }
      : " 12 ");
  });

  it("accepts 80-code-point names and 240-code-point purposes with emoji without UTF-16 truncation", () => {
    const submitAdd = vi.fn();
    render(() => <ManagedSecretAddForm busy={false} onCancel={() => undefined} onSubmit={submitAdd} />);
    const addName = screen.getByTestId("managed-secret-add-name");
    const addPurpose = screen.getByTestId("managed-secret-add-purpose");
    expect(addName.getAttribute("maxlength")).toBeNull();
    expect(addPurpose.getAttribute("maxlength")).toBeNull();

    const maxEmojiName = "🐺".repeat(80);
    const maxEmojiPurpose = "🐺".repeat(240);
    flush(() => fireEvent.input(addName, { target: { value: maxEmojiName } }));
    flush(() => fireEvent.input(addPurpose, { target: { value: maxEmojiPurpose } }));
    flush(() => fireEvent.input(screen.getByTestId("managed-secret-add-value"), { target: { value: "1234" } }));
    flush(() => fireEvent.click(screen.getByTestId("managed-secret-add-submit")));
    expect(submitAdd).toHaveBeenCalledExactlyOnceWith({
      name: maxEmojiName,
      purpose: maxEmojiPurpose,
      value: "1234",
      agentUseEndsAt: "",
    });

    submitAdd.mockClear();
    flush(() => fireEvent.input(addName, { target: { value: "🐺".repeat(81) } }));
    flush(() => fireEvent.click(screen.getByTestId("managed-secret-add-submit")));
    expect(submitAdd).not.toHaveBeenCalled();

    flush(() => fireEvent.input(addName, { target: { value: maxEmojiName } }));
    flush(() => fireEvent.input(addPurpose, { target: { value: "🐺".repeat(241) } }));
    flush(() => fireEvent.click(screen.getByTestId("managed-secret-add-submit")));
    expect(submitAdd).not.toHaveBeenCalled();

    cleanup();

    const submitEdit = vi.fn();
    render(() => (
      <ManagedSecretEditForm
        name="Initial"
        purpose="Initial purpose"
        busy={false}
        onCancel={() => undefined}
        onSubmit={submitEdit}
      />
    ));
    const editName = screen.getByTestId("managed-secret-edit-name");
    const editPurpose = screen.getByTestId("managed-secret-edit-purpose");
    expect(editName.getAttribute("maxlength")).toBeNull();
    expect(editPurpose.getAttribute("maxlength")).toBeNull();

    flush(() => fireEvent.input(editName, { target: { value: maxEmojiName } }));
    flush(() => fireEvent.input(editPurpose, { target: { value: maxEmojiPurpose } }));
    flush(() => fireEvent.click(screen.getByTestId("managed-secret-edit-submit")));
    expect(submitEdit).toHaveBeenCalledExactlyOnceWith({
      name: maxEmojiName,
      purpose: maxEmojiPurpose,
    });
  });
});
