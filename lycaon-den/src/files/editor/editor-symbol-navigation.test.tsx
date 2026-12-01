import { assertNamedControl } from "../../test/controls.ts";
// @vitest-environment jsdom
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { expect, it, vi } from "vitest";
import type { SourceSymbol } from "../../api/types.ts";
import { FilesSymbolMenu, type createEditorSymbolNavigation } from "./editor-symbol-navigation.tsx";

it("leaves IME commit and candidate navigation in the symbol filter before ordinary Enter selects", () => {
  const trigger = document.createElement("button");
  document.body.append(trigger);
  const [symbolFilter, setSymbolFilter] = createSignal("");
  const [symbolActive, setSymbolActive] = createSignal(0);
  const [rows] = createSignal<SourceSymbol[]>([{ name: "target", kind: "function", line: 7 }]);
  const [open] = createSignal(true);
  const [status] = createSignal<"ready" | "loading" | "unavailable">("ready");
  const symbols = {
    symbolMenuOpen: open, symbolFilter, setSymbolFilter, symbolActive, setSymbolActive,
    symbolListId: "qualified-symbol-list", symbols: rows, symbolsStatus: status,
    filteredSymbols: rows, closeSymbolMenu: vi.fn(), toggleSymbolMenu: vi.fn(),
    selectSymbol: vi.fn(), moveSymbolActive: vi.fn(), symbolTrigger: () => trigger,
    observeSource: vi.fn(), setFilterElement: vi.fn(), setMenuElement: vi.fn(),
  } satisfies ReturnType<typeof createEditorSymbolNavigation>;
  render(() => <FilesSymbolMenu symbols={symbols} />);
  const input = assertNamedControl(screen.getByTestId("files-crumb-symbol-filter"), "combobox");
  fireEvent.input(input, { target: { value: "target" } });
  flush();
  for (const composition of [{ isComposing: true }, { keyCode: 229 }]) {
    for (const key of ["Enter", "Escape", "ArrowDown"]) fireEvent.keyDown(input, { key, ...composition });
    expect(symbols.selectSymbol).not.toHaveBeenCalled();
    expect(symbols.closeSymbolMenu).not.toHaveBeenCalled();
    expect(symbols.moveSymbolActive).not.toHaveBeenCalled();
  }
  expect(symbolFilter()).toBe("target");
  fireEvent.keyDown(input, { key: "Enter" });
  expect(symbols.selectSymbol).toHaveBeenCalledWith(7);
  trigger.remove();
});
