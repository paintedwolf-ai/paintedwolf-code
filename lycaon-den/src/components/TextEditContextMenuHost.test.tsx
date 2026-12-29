// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, screen } from "@solidjs/testing-library";
import { TextEditContextMenuHost } from "./TextEditContextMenuHost.tsx";
import {
  setupContextMenuGuard,
  teardownContextMenuGuard,
} from "../platform/interaction/context-menu.ts";

describe("TextEditContextMenuHost with production context-menu guard", () => {
  afterEach(() => {
    teardownContextMenuGuard();
    cleanup();
    document.body.innerHTML = "";
    window.getSelection()?.removeAllRanges();
  });

  it("claims number inputs without falling through to an unrelated document selection while keeping chrome guarded", async () => {
    render(() => <TextEditContextMenuHost />);
    // Install the production guard after the host's listeners, matching non-DEV boot.
    setupContextMenuGuard();

    const prose = document.createElement("p");
    prose.style.userSelect = "text";
    prose.textContent = "unrelated selected text";
    const num = document.createElement("input");
    num.type = "number";
    num.value = "42";
    const chrome = document.createElement("div");
    chrome.style.userSelect = "none";
    document.body.append(prose, num, chrome);

    // Hold a live selection in an unrelated element.
    const range = document.createRange();
    range.selectNodeContents(prose);
    const sel = window.getSelection();
    sel?.removeAllRanges();
    sel?.addRange(range);

    const numEvent = new MouseEvent("contextmenu", {
      bubbles: true,
      cancelable: true,
      button: 2,
      clientX: 20,
      clientY: 20,
    });
    num.dispatchEvent(numEvent);
    expect(numEvent.defaultPrevented).toBe(true);

    // Number input opens the editable quartet (Cut/Copy disabled, Paste/Select all enabled)
    // and does not leak Add to chat from the unrelated selection.
    const cut = await screen.findByTestId("text-edit-cut");
    const copy = screen.getByTestId("text-edit-copy");
    const paste = screen.getByTestId("text-edit-paste");
    const selectAll = screen.getByTestId("text-edit-select-all");
    expect(cut.getAttribute("aria-disabled")).toBe("true");
    expect(copy.getAttribute("aria-disabled")).toBe("true");
    expect(paste.getAttribute("aria-disabled")).not.toBe("true");
    expect(selectAll.getAttribute("aria-disabled")).not.toBe("true");
    expect(screen.queryByTestId("text-edit-add-to-chat")).toBeNull();

    // Non-editable chrome remains preventDefault-ed by the production guard.
    const chromeEvent = new MouseEvent("contextmenu", {
      bubbles: true,
      cancelable: true,
      button: 2,
    });
    chrome.dispatchEvent(chromeEvent);
    expect(chromeEvent.defaultPrevented).toBe(true);
  });
});
