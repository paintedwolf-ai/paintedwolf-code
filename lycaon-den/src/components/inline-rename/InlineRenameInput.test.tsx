import { fireEvent, render, waitFor } from "@solidjs/testing-library";
import { createSignal } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { InlineRenameInput } from "./InlineRenameInput.tsx";

describe("InlineRenameInput", () => {
  it("commits an edited draft", () => {
    const onCommit = vi.fn();
    const onCancel = vi.fn();
    const { getByRole } = render(() => (
      <InlineRenameInput initialValue="Old" onCommit={onCommit} onCancel={onCancel} />
    ));
    const input = getByRole("textbox") as HTMLInputElement;
    fireEvent.input(input, { target: { value: "New" } });
    for (const composition of [{ isComposing: true }, { keyCode: 229 }]) {
      fireEvent.keyDown(input, { key: "Enter", ...composition });
      expect(onCommit).not.toHaveBeenCalled();
      expect(onCancel).not.toHaveBeenCalled();
    }
    fireEvent.keyDown(input, { key: "Enter" });
    expect(onCommit).toHaveBeenCalledWith("New");
    expect(onCancel).not.toHaveBeenCalled();
  });

  it("cancels an unchanged draft", () => {
    const onCommit = vi.fn();
    const onCancel = vi.fn();
    const { getByRole } = render(() => (
      <InlineRenameInput initialValue="Old" onCommit={onCommit} onCancel={onCancel} />
    ));
    fireEvent.keyDown(getByRole("textbox"), { key: "Enter" });
    expect(onCommit).not.toHaveBeenCalled();
    expect(onCancel).toHaveBeenCalled();
  });

  it("focuses and selects the name on mount", () => {
    const { getByRole } = render(() => (
      <InlineRenameInput initialValue="Old" onCommit={vi.fn()} onCancel={vi.fn()} />
    ));
    const input = getByRole("textbox") as HTMLInputElement;
    expect(document.activeElement).toBe(input);
    expect([input.selectionStart, input.selectionEnd]).toEqual([0, "Old".length]);
  });

  it("supports caller-specific selection and blur validation", () => {
    const onCommit = vi.fn();
    const onCancel = vi.fn();
    const { getByRole } = render(() => (
      <InlineRenameInput
        initialValue="main.ts"
        selectionRange={() => ({ start: 0, end: 4 })}
        shouldCommitOnBlur={(value) => !value.includes("/")}
        onCommit={onCommit}
        onCancel={onCancel}
      />
    ));
    const input = getByRole("textbox") as HTMLInputElement;
    expect([input.selectionStart, input.selectionEnd]).toEqual([0, 4]);

    fireEvent.input(input, { target: { value: "other/name.ts" } });
    fireEvent.blur(input);
    expect(onCommit).not.toHaveBeenCalled();
    expect(onCancel).toHaveBeenCalledOnce();
  });

  // A session auto-title can land over SSE while the editor is open. An untouched
  // editor must not write its stale seed value back over the fresh title.
  it("does not commit the seed value when the live value changed underneath", () => {
    const onCommit = vi.fn();
    const onCancel = vi.fn();
    const [title, setTitle] = createSignal("New session");
    const { getByRole } = render(() => (
      <InlineRenameInput initialValue={title()} onCommit={onCommit} onCancel={onCancel} />
    ));
    setTitle("Fix login bug");
    fireEvent.blur(getByRole("textbox"));
    expect(onCommit).not.toHaveBeenCalled();
    expect(onCancel).toHaveBeenCalled();
  });

  it("caps length by Unicode code points rather than UTF-16 code units", () => {
    const onCommit = vi.fn();
    const onCancel = vi.fn();
    const limit = 80;
    const { getByRole } = render(() => (
      <InlineRenameInput
        initialValue="Old"
        maxLength={limit}
        onCommit={onCommit}
        onCancel={onCancel}
      />
    ));
    const input = getByRole("textbox") as HTMLInputElement;

    const exact = "🦊".repeat(limit);
    fireEvent.input(input, { target: { value: exact } });
    expect(input.value).toBe(exact);

    const over = `${exact}🚀`;
    input.value = over;
    input.setSelectionRange(over.length, over.length);
    fireEvent.input(input);
    expect(input.value).toBe(exact);
    expect([input.selectionStart, input.selectionEnd]).toEqual([exact.length, exact.length]);
    fireEvent.keyDown(input, { key: "Enter" });
    expect(onCommit).toHaveBeenCalledWith(exact);
  });

  it("keeps an overlong name open until it fits", () => {
    const onCommit = vi.fn();
    const onCancel = vi.fn();
    const { getByRole } = render(() => (
      <InlineRenameInput initialValue="abcdefgh" maxLength={5} onCommit={onCommit} onCancel={onCancel} />
    ));
    const input = getByRole("textbox");
    fireEvent.input(input, { target: { value: "abcdef" } });
    fireEvent.keyDown(input, { key: "Enter" });
    fireEvent.blur(input);
    expect(onCommit).not.toHaveBeenCalled();
    expect(onCancel).not.toHaveBeenCalled();

    fireEvent.input(input, { target: { value: "abcde" } });
    fireEvent.keyDown(input, { key: "Enter" });
    expect(onCommit).toHaveBeenCalledExactlyOnceWith("abcde");
  });

  it("refuses typing in the middle of a full name while preserving the tail and cursor", () => {
    const { getByRole } = render(() => (
      <InlineRenameInput
        initialValue="abcde"
        maxLength={5}
        onCommit={vi.fn()}
        onCancel={vi.fn()}
      />
    ));
    const input = getByRole("textbox") as HTMLInputElement;

    input.value = "abXcde";
    input.setSelectionRange(3, 3);
    fireEvent.input(input);

    expect(input.value).toBe("abcde");
    expect([input.selectionStart, input.selectionEnd]).toEqual([2, 2]);
  });

  it("trims only the pasted slice over the limit while preserving the tail and cursor", () => {
    const { getByRole } = render(() => (
      <InlineRenameInput
        initialValue="abde"
        maxLength={6}
        onCommit={vi.fn()}
        onCancel={vi.fn()}
      />
    ));
    const input = getByRole("textbox") as HTMLInputElement;

    input.value = "ab12345de";
    input.setSelectionRange(7, 7);
    fireEvent.input(input);

    expect(input.value).toBe("ab12de");
    expect([input.selectionStart, input.selectionEnd]).toEqual([4, 4]);
  });

  it("allows over-limit intermediate IME composition and enforces the limit on compositionend", () => {
    const { getByRole } = render(() => (
      <InlineRenameInput
        initialValue="abde"
        maxLength={6}
        onCommit={vi.fn()}
        onCancel={vi.fn()}
      />
    ));
    const input = getByRole("textbox") as HTMLInputElement;

    fireEvent.compositionStart(input);
    input.value = "abあいうえおde";
    input.setSelectionRange(7, 7);
    fireEvent.input(input, { isComposing: true });
    expect(input.value).toBe("abあいうえおde");

    input.value = "ab漢字言葉de";
    input.setSelectionRange(6, 6);
    fireEvent.compositionEnd(input);
    expect(input.value).toBe("ab漢字de");
    expect([input.selectionStart, input.selectionEnd]).toEqual([4, 4]);
  });

  it("allows an already-overlong name to be shortened step by step without truncating the tail", () => {
    const { getByRole } = render(() => (
      <InlineRenameInput
        initialValue="abcdefg"
        maxLength={5}
        onCommit={vi.fn()}
        onCancel={vi.fn()}
      />
    ));
    const input = getByRole("textbox") as HTMLInputElement;

    input.value = "abcdef";
    input.setSelectionRange(6, 6);
    fireEvent.input(input);
    expect(input.value).toBe("abcdef");

    input.value = "abcXdef";
    input.setSelectionRange(4, 4);
    fireEvent.input(input);
    expect(input.value).toBe("abcdef");
    expect([input.selectionStart, input.selectionEnd]).toEqual([3, 3]);
  });
});

it("allows retry and cancellation after a rejected asynchronous rename", async () => {
  const onCommit = vi.fn(async () => false);
  const onCancel = vi.fn();
  const { getByRole } = render(() => <InlineRenameInput initialValue="old.ts" onCommit={onCommit} onCancel={onCancel} />);
  const input = getByRole("textbox");
  fireEvent.input(input, { target: { value: "taken.ts" } });
  fireEvent.keyDown(input, { key: "Enter" });
  await waitFor(() => expect(onCommit).toHaveBeenCalledOnce());
  fireEvent.input(input, { target: { value: "other.ts" } });
  fireEvent.keyDown(input, { key: "Enter" });
  await waitFor(() => expect(onCommit).toHaveBeenCalledTimes(2));
  await Promise.resolve();
  fireEvent.keyDown(input, { key: "Escape" });
  expect(onCancel).toHaveBeenCalledOnce();
});
