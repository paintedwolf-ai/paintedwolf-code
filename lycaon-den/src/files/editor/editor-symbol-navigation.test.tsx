import { assertNamedControl } from "../../test/controls.ts";
// @vitest-environment jsdom
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createRoot, createSignal, flush } from "solid-js";
import { expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import type { SourceSymbol } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import type { FileBuffer } from "../documents/files-buffer-state.ts";
import { recordOutsideRoot } from "../source/outside-namespace.ts";
import { resetSourceSymbolsCacheForTests } from "../source/source-symbols-cache.ts";
import { createEditorSymbolNavigation, FilesSymbolMenu } from "./editor-symbol-navigation.tsx";

it("leaves IME commit and candidate navigation in the symbol filter before ordinary Enter selects", () => {
  const trigger = document.createElement("button");
  document.body.append(trigger);
  const [symbolFilter, setSymbolFilter] = createSignal("");
  const [symbolActive, setSymbolActive] = createSignal(0);
  const [rows] = createSignal<SourceSymbol[]>([{ name: "target", kind: "function", line: 7 }]);
  const [open] = createSignal(true);
  const [status] = createSignal<"ready" | "loading" | "stale" | "unavailable">("ready");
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

it("re-evaluates symbol requests cleanly on late outside-root registration and invalidation", async () => {
  resetSourceSymbolsCacheForTests();
  const list = vi.fn<LycaonClient["listProjectSourceSymbols"]>(async () => ({
    sha256: "sha-late",
    symbols: [{ name: "lateSym", kind: "function", line: 3 }],
    truncated: false,
  }));
  const client = stubClient({ listProjectSourceSymbols: list });
  const pid = "p-symbol-late-reg";
  const [buf, setBuf] = createSignal({
    rootId: "outside-late-1",
    fileId: "file-late-1",
    path: "tmp/late.ts",
    baseSha256: "sha-late",
    jobId: undefined,
  } as unknown as FileBuffer);

  let nav!: ReturnType<typeof createEditorSymbolNavigation>;
  const dispose = createRoot((stop) => {
    nav = createEditorSymbolNavigation({
      projectId: () => pid,
      sessionId: () => "session-1",
      client: () => client,
      buffer: buf,
      live: () => true,
      chromeReady: () => true,
      currentView: () => undefined,
      onSymbolJump: vi.fn(),
    });
    nav.observeSource();
    return stop;
  });

  try {
    flush();
    await waitFor(() => expect(list).toHaveBeenCalledTimes(1));
    expect(list.mock.calls[0]![2]?.fileId).toBeUndefined();

    // Late registration while the editor is already open forwards fileId.
    recordOutsideRoot(pid, "outside-late-1");
    flush();
    await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
    expect(list.mock.calls[1]![2]).toMatchObject({ fileId: "file-late-1", rootId: "outside-late-1" });
    await waitFor(() => expect(nav.symbols()).toEqual([{ name: "lateSym", kind: "function", line: 3 }]));

    // Replacing the outside root re-evaluates cleanly without untracked signal reads.
    recordOutsideRoot(pid, "outside-late-2");
    flush();
    await waitFor(() => expect(nav.symbolsStatus()).toBe("ready"));

    // An outside buffer without a fileId skips host requests after late registration.
    setBuf({
      rootId: "outside-late-2",
      fileId: undefined,
      path: "tmp/no-id.ts",
      baseSha256: "sha-no-id",
      jobId: undefined,
    } as unknown as FileBuffer);
    flush();
    await waitFor(() => expect(nav.symbolsStatus()).toBe("ready"));
    expect(nav.symbols()).toEqual([]);
    expect(list).toHaveBeenCalledTimes(2);
  } finally {
    dispose();
  }
});

it("reports stale revision separately from an empty symbol list", async () => {
  resetSourceSymbolsCacheForTests();
  const list = vi.fn<LycaonClient["listProjectSourceSymbols"]>(async () => ({
    sha256: "sha-newer-on-disk",
    symbols: [{ name: "movedFn", kind: "function", line: 1 }],
    truncated: false,
  }));
  const client = stubClient({ listProjectSourceSymbols: list });
  const buf = {
    rootId: "r-stale",
    path: "src/stale.ts",
    baseSha256: "sha-older-in-buffer",
    jobId: undefined,
  } as unknown as FileBuffer;

  let nav!: ReturnType<typeof createEditorSymbolNavigation>;
  const dispose = createRoot((stop) => {
    nav = createEditorSymbolNavigation({
      projectId: () => "p-stale-outline",
      sessionId: () => "session-1",
      client: () => client,
      buffer: () => buf,
      live: () => true,
      chromeReady: () => true,
      currentView: () => undefined,
      onSymbolJump: vi.fn(),
    });
    nav.observeSource();
    return stop;
  });

  try {
    flush();
    await waitFor(() => expect(list).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(nav.symbolsStatus()).toBe("stale"));
    expect(nav.symbols()).toEqual([]);
  } finally {
    dispose();
  }
});

it("asks for the outline of the checkout the file was opened from", async () => {
  resetSourceSymbolsCacheForTests();
  const list = vi.fn<LycaonClient["listProjectSourceSymbols"]>(async () => ({
    sha256: "sha-linked",
    symbols: [{ name: "linkedFn", kind: "function", line: 2 }],
    truncated: false,
  }));
  const client = stubClient({ listProjectSourceSymbols: list });
  const buf = {
    rootId: "r-linked",
    path: "src/linked.ts",
    baseSha256: "sha-linked",
    branchId: "worktree:wt-linked",
  } as unknown as FileBuffer;

  let nav!: ReturnType<typeof createEditorSymbolNavigation>;
  const dispose = createRoot((stop) => {
    nav = createEditorSymbolNavigation({
      projectId: () => "p-linked-outline",
      sessionId: () => "session-1",
      client: () => client,
      buffer: () => buf,
      live: () => true,
      chromeReady: () => true,
      currentView: () => undefined,
      onSymbolJump: vi.fn(),
    });
    nav.observeSource();
    return stop;
  });

  try {
    flush();
    await waitFor(() => expect(nav.symbols()).toEqual([{ name: "linkedFn", kind: "function", line: 2 }]));
    expect(list).toHaveBeenCalledExactlyOnceWith("p-linked-outline", "src/linked.ts",
      expect.objectContaining({ rootId: "r-linked", worktreeId: "wt-linked" }));
  } finally {
    dispose();
  }
});
