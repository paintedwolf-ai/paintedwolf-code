// @vitest-environment jsdom
import { Compartment, EditorSelection, EditorState, Facet } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { textEditMenuItems } from "../../components/text-edit-menu-items.ts";
import { APP_SCOPE, noticeScopeKey } from "../../notices/notice-scope.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";

const host = vi.hoisted(() => ({
  platform: null as "macos" | "linux" | null,
  invoke: vi.fn(async (_command: string) => undefined),
}));
vi.mock("../runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../runtime.ts")>()),
  tauriPlatform: () => host.platform,
}));
vi.mock("@tauri-apps/api/core", () => ({ invoke: host.invoke }));
import {
  copyEditable,
  cutEditable,
  editableHasSelection,
  findTextEditable,
  pasteEditable,
  resolveTextEditContext,
  restoreEditableSelection,
  selectAllAroundTarget,
  selectAllEditable,
  selectedTextFromSnapshot,
  selectionCopyTextAtTarget,
  snapshotEditable,
} from "./text-edit-context.ts";

describe("text-edit-context", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
    host.platform = null;
    host.invoke.mockReset();
    host.invoke.mockImplementation(async () => undefined);
    window.getSelection()?.removeAllRanges();
  });

  afterEach(() => {
    registerNoticePublisher(null);
    document.body.innerHTML = "";
    window.getSelection()?.removeAllRanges();
  });

  it("finds textual inputs and textareas, skips file/button inputs", () => {
    const text = document.createElement("input");
    text.type = "text";
    const file = document.createElement("input");
    file.type = "file";
    const area = document.createElement("textarea");
    document.body.append(text, file, area);
    expect(findTextEditable(text)).toBe(text);
    expect(findTextEditable(file)).toBeNull();
    expect(findTextEditable(area)).toBe(area);
  });

  it("resolves editable context and selection-under-cursor Copy", () => {
    const input = document.createElement("input");
    input.value = "hello";
    document.body.appendChild(input);
    input.setSelectionRange(0, 2);
    const editableCtx = resolveTextEditContext(input);
    expect(editableCtx?.kind).toBe("editable");

    const prose = document.createElement("p");
    prose.style.userSelect = "text";
    prose.textContent = "selected copy";
    document.body.appendChild(prose);
    const range = document.createRange();
    range.selectNodeContents(prose);
    window.getSelection()?.addRange(range);
    expect(selectionCopyTextAtTarget(prose)).toBe("selected copy");
    expect(resolveTextEditContext(prose)?.kind).toBe("selection");
  });

  it("does not claim Copy when chrome is right-clicked over a live selection", () => {
    const prose = document.createElement("p");
    prose.style.userSelect = "text";
    prose.textContent = "selected";
    const chrome = document.createElement("div");
    chrome.style.userSelect = "none";
    chrome.textContent = "chrome";
    document.body.append(prose, chrome);
    const range = document.createRange();
    range.selectNodeContents(prose);
    window.getSelection()?.addRange(range);
    expect(selectionCopyTextAtTarget(chrome)).toBeNull();
    expect(resolveTextEditContext(chrome)).toBeNull();
  });

  it("claims Copy when the click is nested chrome inside the selected island", () => {
    const prose = document.createElement("p");
    prose.style.userSelect = "text";
    prose.append("before ");
    const chip = document.createElement("button");
    chip.style.userSelect = "none";
    chip.textContent = "path.ts";
    prose.append(chip, " after");
    document.body.appendChild(prose);
    const range = document.createRange();
    range.selectNodeContents(prose);
    window.getSelection()?.addRange(range);
    expect(selectionCopyTextAtTarget(chip)).toBe("before path.ts after");
    expect(resolveTextEditContext(chip)?.kind).toBe("selection");
  });

  it("does not claim Copy on a sibling selectable island", () => {
    const selected = document.createElement("p");
    selected.style.userSelect = "text";
    selected.textContent = "keep";
    const other = document.createElement("p");
    other.style.userSelect = "text";
    other.textContent = "other";
    document.body.append(selected, other);
    const range = document.createRange();
    range.selectNodeContents(selected);
    window.getSelection()?.addRange(range);
    expect(selectionCopyTextAtTarget(other)).toBeNull();
    expect(resolveTextEditContext(other)).toBeNull();
  });

  it("cuts, copies, pastes, and selects all on a textarea", async () => {
    const writeText = vi.fn(async () => undefined);
    const readText = vi.fn(async () => "ZZ");
    vi.stubGlobal("navigator", {
      clipboard: { writeText, readText },
    });

    const area = document.createElement("textarea");
    area.value = "abcdef";
    document.body.appendChild(area);
    area.setSelectionRange(2, 4);
    const snap = snapshotEditable(area);
    expect(editableHasSelection(snap)).toBe(true);

    await copyEditable(snap);
    expect(writeText).toHaveBeenCalledWith("cd");

    await cutEditable(snap);
    expect(area.value).toBe("abef");
    expect(writeText).toHaveBeenCalledWith("cd");

    const afterCut = snapshotEditable(area);
    await pasteEditable(afterCut);
    expect(readText).toHaveBeenCalled();
    expect(area.value).toContain("ZZ");

    selectAllEditable(snapshotEditable(area));
    expect(area.selectionStart).toBe(0);
    expect(area.selectionEnd).toBe(area.value.length);
  });

  it("honors a canceled beforeinput when a composer intercepts custom paste", async () => {
    vi.stubGlobal("navigator", {
      clipboard: { readText: vi.fn(async () => "large paste") },
    });
    const area = document.createElement("textarea");
    area.value = "keep";
    area.addEventListener("beforeinput", (event) => event.preventDefault());
    document.body.appendChild(area);
    area.setSelectionRange(4, 4);

    await pasteEditable(snapshotEditable(area));

    expect(area.value).toBe("keep");
  });

  it.each(["macos", "linux"] as const)("pastes on %s through the system paste into the restored selection", async (platform) => {
    host.platform = platform;
    const readText = vi.fn(async () => "text must not replace native image paste");
    vi.stubGlobal("navigator", { clipboard: { readText } });
    try {
      const area = document.createElement("textarea");
      area.value = "abcdef";
      document.body.appendChild(area);
      area.setSelectionRange(1, 3);
      const snap = snapshotEditable(area);
      area.setSelectionRange(0, 0);
      area.blur();

      await pasteEditable(snap);

      expect(host.invoke).toHaveBeenCalledWith("paste_into_focused_view");
      expect(readText).not.toHaveBeenCalled();
      expect(document.activeElement).toBe(area);
      expect([area.selectionStart, area.selectionEnd]).toEqual([1, 3]);
      expect(area.value).toBe("abcdef");
    } finally {
      host.platform = null;
    }
  });

  it.each(["macos", "linux"] as const)("routes native paste only to the intended target on %s and cancels on focus switch or supersession", async (platform) => {
    host.platform = platform;
    const first = document.createElement("textarea");
    first.value = "first";
    const second = document.createElement("textarea");
    second.value = "second";
    document.body.append(first, second);

    let firstPastes = 0;
    let secondPastes = 0;
    first.addEventListener("paste", (event) => {
      if (!event.defaultPrevented) firstPastes += 1;
    });
    second.addEventListener("paste", (event) => {
      if (!event.defaultPrevented) secondPastes += 1;
    });

    function dispatchFocusedPaste(): boolean {
      const target = document.activeElement ?? document.body;
      return target.dispatchEvent(new Event("paste", { bubbles: true, cancelable: true }));
    }

    try {
      // Stable target lets through the asked paste and any subsequent own paste in the same field.
      first.focus();
      first.setSelectionRange(0, 5);
      const stableSnap = snapshotEditable(first);
      host.invoke.mockImplementationOnce(async () => {
        await Promise.resolve();
        dispatchFocusedPaste();
        dispatchFocusedPaste();
      });
      await pasteEditable(stableSnap);
      expect(firstPastes).toBe(2);
      expect(secondPastes).toBe(0);

      // Switching focus to a second editable before native paste fires prevents paste in both fields.
      firstPastes = 0;
      secondPastes = 0;
      first.focus();
      first.setSelectionRange(0, 5);
      const switchedSnap = snapshotEditable(first);
      let resolveInvoke!: () => void;
      let markInvokeStarted!: () => void;
      const invokeStarted = new Promise<void>((resolve) => { markInvokeStarted = resolve; });
      host.invoke.mockImplementationOnce(
        () => new Promise<undefined>((resolve) => {
          resolveInvoke = () => resolve(undefined);
          markInvokeStarted();
        }),
      );
      const pending = pasteEditable(switchedSnap);
      await invokeStarted;
      second.focus();
      const allowed = dispatchFocusedPaste();
      resolveInvoke();
      await pending;
      expect(allowed).toBe(false);
      expect(firstPastes).toBe(0);
      expect(secondPastes).toBe(0);

      // Superseding an in-flight native paste cancels the earlier request and leaves the newer one active.
      firstPastes = 0;
      secondPastes = 0;
      first.focus();
      first.setSelectionRange(0, 5);
      const supersededSnap = snapshotEditable(first);
      let resolveFirst!: () => void;
      let markFirstStarted!: () => void;
      const firstStarted = new Promise<void>((resolve) => { markFirstStarted = resolve; });
      let resolveSecond!: () => void;
      let markSecondStarted!: () => void;
      const secondStarted = new Promise<void>((resolve) => { markSecondStarted = resolve; });
      host.invoke.mockImplementationOnce(
        () => new Promise<undefined>((resolve) => {
          resolveFirst = () => resolve(undefined);
          markFirstStarted();
        }),
      );
      const firstRun = pasteEditable(supersededSnap);
      await firstStarted;

      second.focus();
      second.setSelectionRange(0, 6);
      const newerSnap = snapshotEditable(second);
      host.invoke.mockImplementationOnce(
        () => new Promise<undefined>((resolve) => {
          resolveSecond = () => resolve(undefined);
          markSecondStarted();
        }),
      );
      const secondRun = pasteEditable(newerSnap);
      await secondStarted;

      // A late paste targeting the superseded field is rejected, while the active target receives its paste.
      const staleAllowed = first.dispatchEvent(new Event("paste", { bubbles: true, cancelable: true }));
      const newerAllowed = dispatchFocusedPaste();
      resolveFirst();
      resolveSecond();
      await Promise.all([firstRun, secondRun]);
      expect(staleAllowed).toBe(false);
      expect(newerAllowed).toBe(true);
      expect(firstPastes).toBe(0);
      expect(secondPastes).toBe(1);

      // A failing native invoke cleans up its guard at once so another field can paste immediately.
      firstPastes = 0;
      secondPastes = 0;
      second.focus();
      second.setSelectionRange(0, 6);
      const failingSnap = snapshotEditable(second);
      host.invoke.mockRejectedValueOnce(new Error("native paste failed"));
      await expect(pasteEditable(failingSnap)).rejects.toThrow("native paste failed");
      first.focus();
      expect(dispatchFocusedPaste()).toBe(true);
      expect(firstPastes).toBe(1);
      second.focus();
      expect(dispatchFocusedPaste()).toBe(true);
      expect(secondPastes).toBe(1);
    } finally {
      host.platform = null;
    }
  });

  it.each(["macos", "linux"] as const)(
    "pastes into a real CodeMirror editor on %s with and without a selection, and blocks stale edits",
    async (platform) => {
      host.platform = platform;
      host.invoke.mockClear();
      const hostEl = document.createElement("div");
      const menuButton = document.createElement("button");
      document.body.append(hostEl, menuButton);
      const view = new EditorView({
        parent: hostEl,
        state: EditorState.create({
          doc: "hello world",
          selection: EditorSelection.range(0, 5),
        }),
      });

      function dispatchNativeTextPaste(text: string): boolean {
        const target = document.activeElement ?? document.body;
        const event = new Event("paste", { bubbles: true, cancelable: true });
        Object.defineProperty(event, "clipboardData", {
          value: {
            types: ["text/plain"],
            getData: (type: string) => (type === "text/plain" ? text : ""),
          },
        });
        return target.dispatchEvent(event);
      }

      try {
        // With an active selection: restores selection and pastes into CodeMirror.
        const withSelectionSnap = snapshotEditable(view.contentDOM);
        menuButton.focus();
        host.invoke.mockImplementationOnce(async () => {
          dispatchNativeTextPaste("PASTED");
        });
        await pasteEditable(withSelectionSnap);
        expect(host.invoke).toHaveBeenCalledWith("paste_into_focused_view");
        expect(document.activeElement).toBe(view.contentDOM);
        expect(view.state.doc.toString()).toBe("PASTED world");

        // Without a selection (collapsed cursor): restores caret and inserts at cursor.
        view.dispatch({
          changes: { from: 0, to: view.state.doc.length, insert: "hello world" },
          selection: EditorSelection.cursor(6),
        });
        const cursorSnap = snapshotEditable(view.contentDOM);
        menuButton.focus();
        host.invoke.mockClear();
        host.invoke.mockImplementationOnce(async () => {
          dispatchNativeTextPaste("NEW ");
        });
        await pasteEditable(cursorSnap);
        expect(host.invoke).toHaveBeenCalledWith("paste_into_focused_view");
        expect(view.state.doc.toString()).toBe("hello NEW world");

        // Stale document edit while native paste is in flight is still blocked.
        view.dispatch({ selection: EditorSelection.cursor(0) });
        const staleSnap = snapshotEditable(view.contentDOM);
        menuButton.focus();
        let resolveInvoke!: () => void;
        let markStarted!: () => void;
        const started = new Promise<void>((resolve) => { markStarted = resolve; });
        host.invoke.mockImplementationOnce(
          () => new Promise<undefined>((resolve) => {
            resolveInvoke = () => resolve(undefined);
            markStarted();
          }),
        );
        const pending = pasteEditable(staleSnap);
        await started;
        view.dispatch({ changes: { from: 0, to: 0, insert: "!" } });
        const allowed = dispatchNativeTextPaste("STALE");
        resolveInvoke();
        await pending;
        expect(allowed).toBe(false);
        expect(view.state.doc.toString()).toBe("!hello NEW world");
      } finally {
        view.destroy();
        host.platform = null;
      }
    },
  );

  it.each(["macos", "linux"] as const)(
    "guards late native paste after invoke resolves on %s, allows own/pointer/key pastes, and passes image and rich text",
    async (platform) => {
      vi.useFakeTimers();
      host.platform = platform;
      host.invoke.mockClear();
      const first = document.createElement("textarea");
      first.value = "first";
      const second = document.createElement("textarea");
      second.value = "second";
      document.body.append(first, second);

      let firstPastes = 0;
      let secondPastes = 0;
      let receivedHtml = "";
      let receivedImageName = "";
      first.addEventListener("paste", (event) => {
        if (event.defaultPrevented) return;
        firstPastes += 1;
        const data = (event as ClipboardEvent).clipboardData;
        if (data) {
          const html = data.getData("text/html");
          if (html) receivedHtml = html;
          const file = data.files?.[0];
          if (file) receivedImageName = file.name;
        }
      });
      second.addEventListener("paste", (event) => {
        if (!event.defaultPrevented) secondPastes += 1;
      });

      try {
        // 1. Paste arrives AFTER invoke resolves: asked field receives it, and a follow-up own paste also arrives.
        first.focus();
        first.setSelectionRange(0, 5);
        await pasteEditable(snapshotEditable(first));
        const afterResolveAllowed = first.dispatchEvent(
          new Event("paste", { bubbles: true, cancelable: true }),
        );
        const ownSecondAllowed = first.dispatchEvent(
          new Event("paste", { bubbles: true, cancelable: true }),
        );
        expect(afterResolveAllowed).toBe(true);
        expect(ownSecondAllowed).toBe(true);
        expect(firstPastes).toBe(2);

        // 2. Late paste after invoke resolves with moved focus (no user key/pointer action) is blocked.
        firstPastes = 0;
        secondPastes = 0;
        first.focus();
        first.setSelectionRange(0, 5);
        await pasteEditable(snapshotEditable(first));
        second.focus();
        const lateMovedAllowed = second.dispatchEvent(
          new Event("paste", { bubbles: true, cancelable: true }),
        );
        expect(lateMovedAllowed).toBe(false);
        expect(firstPastes).toBe(0);
        expect(secondPastes).toBe(0);

        // 3. Upper limit after resolve clears a guard whose paste never arrives.
        await vi.advanceTimersByTimeAsync(5_000);
        const afterLimitAllowed = second.dispatchEvent(
          new Event("paste", { bubbles: true, cancelable: true }),
        );
        expect(afterLimitAllowed).toBe(true);
        expect(secondPastes).toBe(1);

        // 4. Pointer press in another field ends the guard so paste there arrives.
        secondPastes = 0;
        first.focus();
        first.setSelectionRange(0, 5);
        await pasteEditable(snapshotEditable(first));
        second.focus();
        second.dispatchEvent(new Event("pointerdown", { bubbles: true, cancelable: true }));
        const pointerPasteAllowed = second.dispatchEvent(
          new Event("paste", { bubbles: true, cancelable: true }),
        );
        expect(pointerPasteAllowed).toBe(true);
        expect(secondPastes).toBe(1);

        // 5. Key press in another field ends the guard so paste there arrives even after >250ms.
        secondPastes = 0;
        first.focus();
        first.setSelectionRange(0, 5);
        await pasteEditable(snapshotEditable(first));
        second.focus();
        second.dispatchEvent(
          new KeyboardEvent("keydown", { key: "a", bubbles: true, cancelable: true }),
        );
        await vi.advanceTimersByTimeAsync(400);
        const keyPasteAllowed = second.dispatchEvent(
          new Event("paste", { bubbles: true, cancelable: true }),
        );
        expect(keyPasteAllowed).toBe(true);
        expect(secondPastes).toBe(1);

        // 6. Image and rich text paste events arrive at the handler after invoke resolves.
        firstPastes = 0;
        receivedHtml = "";
        receivedImageName = "";
        first.focus();
        first.setSelectionRange(0, 5);
        await pasteEditable(snapshotEditable(first));
        const imageEvent = new Event("paste", { bubbles: true, cancelable: true });
        const pngFile = new File(["png-bytes"], "diagram.png", { type: "image/png" });
        Object.defineProperty(imageEvent, "clipboardData", {
          value: {
            types: ["Files"],
            files: [pngFile],
            getData: () => "",
          },
        });
        expect(first.dispatchEvent(imageEvent)).toBe(true);
        expect(receivedImageName).toBe("diagram.png");

        first.focus();
        first.setSelectionRange(0, 5);
        await pasteEditable(snapshotEditable(first));
        const richEvent = new Event("paste", { bubbles: true, cancelable: true });
        Object.defineProperty(richEvent, "clipboardData", {
          value: {
            types: ["text/html", "text/plain"],
            files: [],
            getData: (type: string) => (type === "text/html" ? "<b>bold</b>" : "bold"),
          },
        });
        expect(first.dispatchEvent(richEvent)).toBe(true);
        expect(receivedHtml).toBe("<b>bold</b>");
        expect(firstPastes).toBe(2);
      } finally {
        vi.useRealTimers();
        host.platform = null;
      }
    },
  );

  it("disables mutate paths on read-only inputs", async () => {
    const writeText = vi.fn(async () => undefined);
    vi.stubGlobal("navigator", {
      clipboard: { writeText, readText: vi.fn(async () => "x") },
    });
    const input = document.createElement("input");
    input.value = "abc";
    input.readOnly = true;
    document.body.appendChild(input);
    input.setSelectionRange(0, 3);
    const snap = snapshotEditable(input);
    expect(snap.readOnly).toBe(true);
    await cutEditable(snap);
    expect(input.value).toBe("abc");
    await pasteEditable(snap);
    expect(input.value).toBe("abc");
  });

  it("selects the largest selectable ancestor", () => {
    const outer = document.createElement("div");
    outer.style.userSelect = "text";
    outer.textContent = "outer ";
    const inner = document.createElement("span");
    inner.style.userSelect = "text";
    inner.textContent = "inner";
    outer.appendChild(inner);
    document.body.appendChild(outer);
    selectAllAroundTarget(inner);
    expect(window.getSelection()?.toString()).toBe("outer inner");
  });

  describe("async cut and paste safety", () => {
    function deferred<T>() {
      let resolve!: (value: T) => void;
      let reject!: (reason?: unknown) => void;
      const promise = new Promise<T>((res, rej) => {
        resolve = res;
        reject = rej;
      });
      return { promise, resolve, reject };
    }

    it("aborts cut before mutation or input events when clipboard write fails, without exposing text", async () => {
      const secret = "sensitive-selection";
      const writeText = vi.fn(async () => {
        throw new Error(`clipboard denied for ${secret}`);
      });
      vi.stubGlobal("navigator", { clipboard: { writeText } });

      // Textarea
      const area = document.createElement("textarea");
      area.value = `${secret} tail`;
      document.body.appendChild(area);
      area.setSelectionRange(0, secret.length);
      const areaInputs: string[] = [];
      area.addEventListener("input", (e) => areaInputs.push((e as InputEvent).inputType));
      const areaErr = await cutEditable(snapshotEditable(area)).catch((e: unknown) => e);
      expect(areaErr).toBeInstanceOf(Error);
      expect((areaErr as Error).message).not.toContain(secret);
      expect(area.value).toBe(`${secret} tail`);
      expect(areaInputs).toEqual([]);

      // CodeMirror
      const cmHost = document.createElement("div");
      document.body.appendChild(cmHost);
      const view = new EditorView({
        parent: cmHost,
        state: EditorState.create({
          doc: `${secret} tail`,
          selection: EditorSelection.range(0, secret.length),
        }),
      });
      const cmErr = await cutEditable(snapshotEditable(view.contentDOM)).catch((e: unknown) => e);
      expect(cmErr).toBeInstanceOf(Error);
      expect((cmErr as Error).message).not.toContain(secret);
      expect(view.state.doc.toString()).toBe(`${secret} tail`);
      view.destroy();

      // ContentEditable
      const editable = document.createElement("div");
      editable.contentEditable = "true";
      editable.textContent = `${secret} tail`;
      document.body.appendChild(editable);
      const range = document.createRange();
      range.setStart(editable.firstChild!, 0);
      range.setEnd(editable.firstChild!, secret.length);
      window.getSelection()?.removeAllRanges();
      window.getSelection()?.addRange(range);
      const ceInputs: string[] = [];
      editable.addEventListener("input", (e) => ceInputs.push((e as InputEvent).inputType));
      const ceErr = await cutEditable(snapshotEditable(editable)).catch((e: unknown) => e);
      expect(ceErr).toBeInstanceOf(Error);
      expect((ceErr as Error).message).not.toContain(secret);
      expect(editable.textContent).toBe(`${secret} tail`);
      expect(ceInputs).toEqual([]);
    });

    it("preserves successful cut across CodeMirror and contentEditable", async () => {
      const writeText = vi.fn(async () => undefined);
      vi.stubGlobal("navigator", { clipboard: { writeText } });

      const cmHost = document.createElement("div");
      document.body.appendChild(cmHost);
      const view = new EditorView({
        parent: cmHost,
        state: EditorState.create({
          doc: "alpha beta",
          selection: EditorSelection.range(0, 6),
        }),
      });
      await cutEditable(snapshotEditable(view.contentDOM));
      expect(writeText).toHaveBeenCalledWith("alpha ");
      expect(view.state.doc.toString()).toBe("beta");
      view.destroy();

      const editable = document.createElement("div");
      editable.contentEditable = "true";
      editable.textContent = "alpha beta";
      document.body.appendChild(editable);
      const range = document.createRange();
      range.setStart(editable.firstChild!, 0);
      range.setEnd(editable.firstChild!, 6);
      window.getSelection()?.removeAllRanges();
      window.getSelection()?.addRange(range);
      await cutEditable(snapshotEditable(editable));
      expect(writeText).toHaveBeenCalledWith("alpha ");
      expect(editable.textContent).toBe("beta");
    });

    it("aborts cut and async paste when a CodeMirror view is destroyed mid-flight without falling through", async () => {
      const cutHost = document.createElement("div");
      document.body.appendChild(cutHost);
      const cutView = new EditorView({
        parent: cutHost,
        state: EditorState.create({
          doc: "hello world",
          selection: EditorSelection.range(0, 5),
        }),
      });
      const cutGate = deferred<void>();
      vi.stubGlobal("navigator", { clipboard: { writeText: () => cutGate.promise } });
      const cutInputs: string[] = [];
      cutView.contentDOM.addEventListener("input", (e) => cutInputs.push((e as InputEvent).inputType));

      const cutSnap = snapshotEditable(cutView.contentDOM);
      const pendingCut = cutEditable(cutSnap);
      cutView.destroy();
      cutGate.resolve(undefined);
      await expect(pendingCut).resolves.toBeUndefined();
      expect(cutInputs).toEqual([]);

      const pasteHost = document.createElement("div");
      document.body.appendChild(pasteHost);
      const pasteView = new EditorView({
        parent: pasteHost,
        state: EditorState.create({
          doc: "hello world",
          selection: EditorSelection.range(0, 5),
        }),
      });
      const pasteGate = deferred<string>();
      vi.stubGlobal("navigator", { clipboard: { readText: () => pasteGate.promise } });
      const pasteInputs: string[] = [];
      pasteView.contentDOM.addEventListener("input", (e) => pasteInputs.push((e as InputEvent).inputType));

      const pasteSnap = snapshotEditable(pasteView.contentDOM);
      const pendingPaste = pasteEditable(pasteSnap);
      pasteView.destroy();
      pasteGate.resolve("INSERTED");
      await expect(pendingPaste).resolves.toBeUndefined();
      expect(pasteInputs).toEqual([]);
    });

    it("aborts cut and async paste when the target becomes read-only while awaiting clipboard", async () => {
      // Textarea
      const area = document.createElement("textarea");
      area.value = "hello world";
      document.body.appendChild(area);
      area.setSelectionRange(0, 5);
      const areaInputs: string[] = [];
      area.addEventListener("input", (e) => areaInputs.push((e as InputEvent).inputType));

      const cutGate = deferred<void>();
      vi.stubGlobal("navigator", { clipboard: { writeText: () => cutGate.promise } });
      const cutPending = cutEditable(snapshotEditable(area));
      area.readOnly = true;
      cutGate.resolve(undefined);
      await cutPending;
      expect(area.value).toBe("hello world");
      expect(areaInputs).toEqual([]);

      area.readOnly = false;
      area.setSelectionRange(5, 5);
      const pasteGate = deferred<string>();
      vi.stubGlobal("navigator", { clipboard: { readText: () => pasteGate.promise } });
      const pastePending = pasteEditable(snapshotEditable(area));
      area.readOnly = true;
      pasteGate.resolve("!");
      await pastePending;
      expect(area.value).toBe("hello world");
      expect(areaInputs).toEqual([]);

      // CodeMirror readOnly compartment flip
      const readOnlyComp = new Compartment();
      const cmHost = document.createElement("div");
      document.body.appendChild(cmHost);
      const view = new EditorView({
        parent: cmHost,
        state: EditorState.create({
          doc: "hello world",
          selection: EditorSelection.range(0, 5),
          extensions: [readOnlyComp.of(EditorState.readOnly.of(false))],
        }),
      });
      const cmGate = deferred<string>();
      vi.stubGlobal("navigator", { clipboard: { readText: () => cmGate.promise } });
      const cmPending = pasteEditable(snapshotEditable(view.contentDOM));
      view.dispatch({ effects: readOnlyComp.reconfigure(EditorState.readOnly.of(true)) });
      cmGate.resolve("BLOCKED");
      await cmPending;
      expect(view.state.doc.toString()).toBe("hello world");
      view.destroy();
    });

    it("aborts cut and async paste when intervening edits change the document", async () => {
      // Textarea intervening edit
      const area = document.createElement("textarea");
      area.value = "hello world";
      document.body.appendChild(area);
      area.setSelectionRange(0, 5);
      const cutGate = deferred<void>();
      vi.stubGlobal("navigator", { clipboard: { writeText: () => cutGate.promise } });
      const pendingCut = cutEditable(snapshotEditable(area));
      area.value = "XYZ hello world";
      cutGate.resolve(undefined);
      await pendingCut;
      expect(area.value).toBe("XYZ hello world");

      area.setSelectionRange(0, 3);
      const pasteGate = deferred<string>();
      vi.stubGlobal("navigator", { clipboard: { readText: () => pasteGate.promise } });
      const pendingPaste = pasteEditable(snapshotEditable(area));
      area.value = "NEW";
      pasteGate.resolve("PASTED");
      await pendingPaste;
      expect(area.value).toBe("NEW");

      // CodeMirror doc shrink must not throw RangeError
      const cmHost = document.createElement("div");
      document.body.appendChild(cmHost);
      const view = new EditorView({
        parent: cmHost,
        state: EditorState.create({
          doc: "hello world",
          selection: EditorSelection.range(6, 11),
        }),
      });
      const cmCutGate = deferred<void>();
      vi.stubGlobal("navigator", { clipboard: { writeText: () => cmCutGate.promise } });
      const pendingCmCut = cutEditable(snapshotEditable(view.contentDOM));
      view.dispatch({ changes: { from: 0, to: 11, insert: "hi" } });
      cmCutGate.resolve(undefined);
      await expect(pendingCmCut).resolves.toBeUndefined();
      expect(view.state.doc.toString()).toBe("hi");

      view.dispatch({ changes: { from: 0, to: 2, insert: "hello world" }, selection: EditorSelection.range(6, 11) });
      const cmPasteGate = deferred<string>();
      vi.stubGlobal("navigator", { clipboard: { readText: () => cmPasteGate.promise } });
      const pendingCmPaste = pasteEditable(snapshotEditable(view.contentDOM));
      view.dispatch({ changes: { from: 0, to: 11, insert: "hi" } });
      cmPasteGate.resolve("PASTED");
      await expect(pendingCmPaste).resolves.toBeUndefined();
      expect(view.state.doc.toString()).toBe("hi");
      view.destroy();
    });

    it("honors a canceled beforeinput on cutEditable without mutating or firing input", async () => {
      vi.stubGlobal("navigator", { clipboard: { writeText: vi.fn(async () => undefined) } });
      const area = document.createElement("textarea");
      area.value = "keep me";
      const inputs: string[] = [];
      area.addEventListener("beforeinput", (event) => event.preventDefault());
      area.addEventListener("input", (event) => inputs.push((event as InputEvent).inputType));
      document.body.appendChild(area);
      area.setSelectionRange(0, 4);

      await cutEditable(snapshotEditable(area));

      expect(area.value).toBe("keep me");
      expect(inputs).toEqual([]);
    });

    it("routes failed context-menu Cut through notice handling without unhandled rejections or leaking text", async () => {
      const notices = createNoticeStore();
      registerNoticePublisher(notices);
      const secret = "top-secret-token";
      vi.stubGlobal("navigator", {
        clipboard: {
          writeText: vi.fn(async () => {
            throw new Error(`write failed: ${secret}`);
          }),
        },
      });

      const area = document.createElement("textarea");
      area.value = `${secret} rest`;
      document.body.appendChild(area);
      area.focus();
      area.setSelectionRange(0, secret.length);
      const ctx = resolveTextEditContext(area);
      expect(ctx?.kind).toBe("editable");
      // Simulate menu focus moving away from the field before selection.
      area.blur();

      const cutItem = textEditMenuItems(ctx!).find((item) => item.label === "Cut");
      expect(cutItem && "onSelect" in cutItem).toBe(true);
      cutItem?.onSelect?.();

      await vi.waitFor(() => {
        const published = notices.index().get(noticeScopeKey(APP_SCOPE)) ?? [];
        expect(published).toHaveLength(1);
        expect(published[0]?.severity).toBe("error");
        expect(published[0]?.title ?? "").not.toContain(secret);
        expect(published[0]?.message ?? "").not.toContain(secret);
      });
      expect(area.value).toBe(`${secret} rest`);
    });

    it("aborts mutation when a mounted beforeinput or focus listener synchronously changes value or writability", async () => {
      // beforeinput listener mutates value synchronously
      vi.stubGlobal("navigator", { clipboard: { writeText: vi.fn(async () => undefined), readText: vi.fn(async () => "CLIP") } });
      const beforeInputArea = document.createElement("textarea");
      beforeInputArea.value = "hello world";
      const beforeInputs: string[] = [];
      beforeInputArea.addEventListener("beforeinput", () => {
        beforeInputArea.value = "listener edited";
      });
      beforeInputArea.addEventListener("input", (e) => beforeInputs.push((e as InputEvent).inputType));
      document.body.appendChild(beforeInputArea);
      beforeInputArea.setSelectionRange(0, 5);

      await cutEditable(snapshotEditable(beforeInputArea));
      expect(beforeInputArea.value).toBe("listener edited");
      expect(beforeInputs).toEqual([]);

      // focus listener flips readOnly / value synchronously during paste
      const focusArea = document.createElement("textarea");
      focusArea.value = "hello world";
      const focusInputs: string[] = [];
      focusArea.addEventListener("focus", () => {
        focusArea.value = "focus edited";
        focusArea.readOnly = true;
      });
      focusArea.addEventListener("input", (e) => focusInputs.push((e as InputEvent).inputType));
      document.body.appendChild(focusArea);
      focusArea.setSelectionRange(0, 5);
      focusArea.blur();

      await pasteEditable(snapshotEditable(focusArea));
      expect(focusArea.value).toBe("focus edited");
      expect(focusInputs).toEqual([]);
    });

    it("distinguishes active user reselection while focused from intentional menu focus movement", async () => {
      // Active user reselection while focused aborts pending cut and paste
      const activeArea = document.createElement("textarea");
      activeArea.value = "hello world";
      document.body.appendChild(activeArea);
      activeArea.focus();
      activeArea.setSelectionRange(0, 5);
      const cutGate = deferred<void>();
      vi.stubGlobal("navigator", { clipboard: { writeText: () => cutGate.promise } });
      const pendingCut = cutEditable(snapshotEditable(activeArea));
      activeArea.setSelectionRange(6, 11);
      cutGate.resolve(undefined);
      await pendingCut;
      expect(activeArea.value).toBe("hello world");

      // Contrast: focus moving to a menu preserves the captured selection snapshot
      const menuArea = document.createElement("textarea");
      menuArea.value = "hello world";
      const menuButton = document.createElement("button");
      document.body.append(menuArea, menuButton);
      menuArea.focus();
      menuArea.setSelectionRange(0, 5);
      const menuSnap = snapshotEditable(menuArea);
      menuButton.focus();
      expect(document.activeElement).toBe(menuButton);
      vi.stubGlobal("navigator", { clipboard: { writeText: vi.fn(async () => undefined) } });
      await cutEditable(menuSnap);
      expect(menuArea.value).toBe(" world");
    });

    it("aborts CodeMirror cut/paste on same-view owner rebind with equal text or explicit reselection, while allowing menu blur", async () => {
      const ownerFacet = Facet.define<string, string | undefined>({ combine: (v) => v[0] });
      const ownerComp = new Compartment();
      const hostEl = document.createElement("div");
      const menuButton = document.createElement("button");
      document.body.append(hostEl, menuButton);
      const view = new EditorView({
        parent: hostEl,
        state: EditorState.create({
          doc: "equal text",
          selection: EditorSelection.range(0, 5),
          extensions: [ownerComp.of(ownerFacet.of("doc-a"))],
        }),
      });

      // Same connected view rebinds to a different document owner with identical text -> abort
      const rebindGate = deferred<void>();
      vi.stubGlobal("navigator", { clipboard: { writeText: () => rebindGate.promise } });
      const pendingRebind = cutEditable(snapshotEditable(view.contentDOM));
      view.dispatch({ effects: ownerComp.reconfigure(ownerFacet.of("doc-b")) });
      rebindGate.resolve(undefined);
      await pendingRebind;
      expect(view.state.doc.toString()).toBe("equal text");

      // Explicit reselection on CodeMirror -> abort
      const reselGate = deferred<string>();
      vi.stubGlobal("navigator", { clipboard: { readText: () => reselGate.promise } });
      const pendingResel = pasteEditable(snapshotEditable(view.contentDOM));
      view.dispatch({ selection: EditorSelection.cursor(10) });
      reselGate.resolve("PASTED");
      await pendingResel;
      expect(view.state.doc.toString()).toBe("equal text");

      // Contrast: ordinary menu blur preserves the captured snapshot and completes cut
      view.dispatch({ selection: EditorSelection.range(0, 5) });
      const blurSnap = snapshotEditable(view.contentDOM);
      menuButton.focus();
      vi.stubGlobal("navigator", { clipboard: { writeText: vi.fn(async () => undefined) } });
      await cutEditable(blurSnap);
      expect(view.state.doc.toString()).toBe(" text");
      view.destroy();
    });
  });

  it("focuses number inputs for native paste without throwing and avoids fabricated web partial replacement", async () => {
    const readText = vi.fn(async () => "9");
    const writeText = vi.fn(async () => undefined);
    vi.stubGlobal("navigator", { clipboard: { readText, writeText } });

    const num = document.createElement("input");
    num.type = "number";
    num.value = "42";
    const text = document.createElement("input");
    text.type = "text";
    text.value = "42";
    const password = document.createElement("input");
    password.type = "password";
    password.value = "42";
    document.body.append(num, text, password);

    expect(findTextEditable(num)).toBe(num);
    expect(findTextEditable(text)).toBe(text);
    expect(findTextEditable(password)).toBe(password);

    selectAllEditable(snapshotEditable(num));
    selectAllEditable(snapshotEditable(text));
    selectAllEditable(snapshotEditable(password));

    const numSnap = snapshotEditable(num);
    const textSnap = snapshotEditable(text);
    const passwordSnap = snapshotEditable(password);

    expect(editableHasSelection(numSnap)).toBe(false);
    expect(selectedTextFromSnapshot(numSnap)).toBe("");
    expect(() => restoreEditableSelection(numSnap)).not.toThrow();
    expect(document.activeElement).toBe(num);

    // Web fallback: number input does not fabricate 0..0 partial replacement; text and password replace selection.
    await pasteEditable(numSnap);
    await pasteEditable(textSnap);
    await pasteEditable(passwordSnap);
    expect(num.value).toBe("42");
    expect(text.value).toBe("9");
    expect(password.value).toBe("9");

    // Native Tauri paste focuses number input and invokes native paste without throwing.
    host.platform = "macos";
    host.invoke.mockClear();
    num.blur();
    try {
      await pasteEditable(numSnap);
      expect(document.activeElement).toBe(num);
      expect(host.invoke).toHaveBeenCalledWith("paste_into_focused_view");
    } finally {
      host.platform = null;
    }
  });

  it("handles an input whose type changes from text to number after snapshot without throwing or partial replacement", async () => {
    const readText = vi.fn(async () => "9");
    const writeText = vi.fn(async () => undefined);
    vi.stubGlobal("navigator", { clipboard: { readText, writeText } });

    const input = document.createElement("input");
    input.type = "text";
    input.value = "42";
    document.body.appendChild(input);
    input.setSelectionRange(0, 2);

    const snap = snapshotEditable(input);
    expect(editableHasSelection(snap)).toBe(true);

    input.type = "number";
    expect(editableHasSelection(snap)).toBe(false);
    expect(selectedTextFromSnapshot(snap)).toBe("");
    expect(() => restoreEditableSelection(snap)).not.toThrow();

    await cutEditable(snap);
    expect(input.value).toBe("42");
    expect(writeText).not.toHaveBeenCalled();

    await pasteEditable(snap);
    expect(input.value).toBe("42");
  });
});
