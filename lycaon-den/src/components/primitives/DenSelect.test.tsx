import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { createSignal, flush } from "solid-js";
import { DenSelect } from "./DenSelect.tsx";

const OPTIONS = [
  { value: "alpha", label: "Alpha" },
  { value: "blocked", label: "Blocked", disabled: true },
  { value: "bravo", label: "Bravo", description: "Second choice" },
] as const;

beforeEach(() => {
  Element.prototype.scrollIntoView = vi.fn();
});

describe("DenSelect", () => {
  it.each(["pointer", "keyboard"])("holds an open choice while disabled, then resumes through %s", (input) => {
    const [disabled, setDisabled] = createSignal(false);
    const change = vi.fn();
    render(() => <DenSelect aria-label="Preset" options={OPTIONS} value="alpha" disabled={disabled()} onValueChange={change} />);
    fireEvent.click(screen.getByRole("button", { name: "Preset" }));
    flush();
    const listbox = screen.getByRole("listbox");
    fireEvent.keyDown(listbox, { key: "End" });
    flush();
    const pick = () => input === "pointer"
      ? fireEvent.click(screen.getByRole("option", { name: /Bravo/ }))
      : fireEvent.keyDown(listbox, { key: "Enter" });
    setDisabled(true);
    flush();
    for (const option of screen.getAllByRole("option")) {
      expect(option.getAttribute("aria-disabled")).toBe("true");
    }
    pick();
    flush();
    expect(change).not.toHaveBeenCalled();
    expect(screen.getByRole("listbox")).toBe(listbox);
    setDisabled(false);
    flush();
    expect(screen.getByRole("option", { name: /Blocked/ }).getAttribute("aria-disabled")).toBe("true");
    pick();
    flush();
    expect(change).toHaveBeenCalledExactlyOnceWith("bravo");
    expect(screen.queryByRole("listbox")).toBeNull();
  });

  it("opens a themed listbox and commits a pointer choice", async () => {
    const changed: string[] = [];
    render(() => (
      <DenSelect
        aria-label="Preset"
        data-testid="preset"
        options={OPTIONS}
        value="alpha"
        onValueChange={(value) => changed.push(value)}
      />
    ));

    const trigger = screen.getByTestId("preset");
    expect(trigger.tagName).toBe("BUTTON");
    expect(trigger.textContent).toContain("Alpha");
    fireEvent.click(trigger);
    flush();

    const listbox = screen.getByRole("listbox", { name: "Preset" });
    await waitFor(() => expect(document.activeElement).toBe(listbox));
    expect(
      screen.getByRole("option", { name: /Bravo/ }).getAttribute("aria-selected"),
    ).toBe("false");

    fireEvent.click(screen.getByRole("option", { name: /Bravo/ }));
    flush();
    expect(changed).toEqual(["bravo"]);
    expect(screen.queryByRole("listbox")).toBeNull();
  });

  it("reopens without leaking a computation per open", () => {
    // Settings rows change a value several times in one sitting.
    const Example = () => {
      const [value, setValue] = createSignal("alpha");
      return (
        <DenSelect
          data-testid="preset"
          aria-label="Preset"
          options={OPTIONS}
          value={value()}
          onValueChange={setValue}
        />
      );
    };
    render(() => <Example />);
    for (const label of [/Bravo/, /Alpha/, /Bravo/, /Alpha/]) {
      fireEvent.click(screen.getByTestId("preset"));
      flush();
      fireEvent.click(screen.getByRole("option", { name: label }));
      flush();
    }
    expect(screen.getByTestId("preset").textContent).toContain("Alpha");
  });

  it("provides controlled value updates without retaining stale display text", () => {
    const Example = () => {
      const [value, setValue] = createSignal("alpha");
      return (
        <DenSelect
          data-testid="preset"
          aria-label="Preset"
          options={OPTIONS}
          value={value()}
          onValueChange={setValue}
        />
      );
    };
    render(() => <Example />);
    fireEvent.click(screen.getByTestId("preset"));
    flush();
    fireEvent.click(screen.getByRole("option", { name: /Bravo/ }));
    flush();
    expect(screen.getByTestId("preset").textContent).toContain("Bravo");
  });

  it("supports arrows, Home/End, selection, and skips disabled options", async () => {
    const onValueChange = vi.fn();
    render(() => (
      <DenSelect
        data-testid="preset"
        aria-label="Preset"
        options={OPTIONS}
        value="alpha"
        onValueChange={onValueChange}
      />
    ));
    const trigger = screen.getByTestId("preset");
    fireEvent.keyDown(trigger, { key: "ArrowDown" });
    flush();
    const listbox = screen.getByRole("listbox");
    await waitFor(() => expect(document.activeElement).toBe(listbox));

    fireEvent.keyDown(listbox, { key: "ArrowDown" });
    flush();
    expect(listbox.getAttribute("aria-activedescendant")).toContain("option-2");
    fireEvent.keyDown(listbox, { key: "Home" });
    flush();
    expect(listbox.getAttribute("aria-activedescendant")).toContain("option-0");
    fireEvent.keyDown(listbox, { key: "End" });
    flush();
    expect(listbox.getAttribute("aria-activedescendant")).toContain("option-2");
    fireEvent.keyDown(listbox, { key: "Enter" });
    flush();
    expect(onValueChange).toHaveBeenCalledOnce();
  });

  it("supports typeahead and restores focus on Escape", async () => {
    render(() => (
      <DenSelect
        data-testid="preset"
        aria-label="Preset"
        options={OPTIONS}
        value="alpha"
      />
    ));
    const trigger = screen.getByTestId("preset");
    fireEvent.keyDown(trigger, { key: "b" });
    flush();
    const listbox = screen.getByRole("listbox");
    expect(listbox.getAttribute("aria-activedescendant")).toContain("option-2");
    fireEvent.keyDown(listbox, { key: "Escape" });
    flush();
    await waitFor(() => expect(document.activeElement).toBe(trigger));
  });

  it("does not open when disabled and closes on an outside mouse press", () => {
    const view = render(() => (
      <DenSelect
        data-testid="preset"
        aria-label="Preset"
        options={OPTIONS}
        value="alpha"
        disabled
      />
    ));
    fireEvent.click(screen.getByTestId("preset"));
    flush();
    expect(screen.queryByRole("listbox")).toBeNull();
    view.unmount();

    render(() => (
      <DenSelect
        data-testid="active-preset"
        aria-label="Preset"
        options={OPTIONS}
        value="alpha"
      />
    ));
    fireEvent.click(screen.getByTestId("active-preset"));
    flush();
    expect(screen.getByRole("listbox")).toBeTruthy();
    fireEvent.mouseDown(document.body);
    flush();
    expect(screen.queryByRole("listbox")).toBeNull();
  });

  it("takes focus without scrolling its ancestors", async () => {
    const opts: FocusOptions[] = [];
    const focus = HTMLElement.prototype.focus;
    HTMLElement.prototype.focus = function (options?: FocusOptions) {
      if (this.getAttribute("role") === "listbox") opts.push(options ?? {});
      return focus.call(this, options);
    };
    try {
      render(() => (
        <DenSelect
          data-testid="preset"
          aria-label="Preset"
          options={OPTIONS}
          value="alpha"
        />
      ));
      fireEvent.click(screen.getByTestId("preset"));
      flush();
      await waitFor(() => expect(opts.length).toBeGreaterThan(0));
      expect(opts.every((o) => o.preventScroll === true)).toBe(true);
    } finally {
      HTMLElement.prototype.focus = focus;
    }
  });

  it("never asks an ancestor to scroll it into view", async () => {
    const calls: string[] = [];
    const original = Element.prototype.scrollIntoView;
    Element.prototype.scrollIntoView = function () {
      calls.push(this.className || this.nodeName);
    };
    try {
      render(() => (
        <DenSelect
          data-testid="preset"
          aria-label="Preset"
          options={OPTIONS}
          value="bravo"
        />
      ));
      fireEvent.click(screen.getByTestId("preset"));
      flush();
      await waitFor(() => expect(screen.getByRole("listbox")).toBeTruthy());
      fireEvent.keyDown(screen.getByRole("listbox"), { key: "ArrowDown" });
      flush();
      await waitFor(() => expect(screen.getByRole("listbox")).toBeTruthy());
      expect(calls).toEqual([]);
    } finally {
      Element.prototype.scrollIntoView = original;
    }
  });

  it("re-anchors on scroll instead of dismissing", () => {
    render(() => (
      <DenSelect
        data-testid="preset"
        aria-label="Preset"
        options={OPTIONS}
        value="alpha"
      />
    ));

    fireEvent.click(screen.getByTestId("preset"));
    flush();
    const listbox = screen.getByRole("listbox");

    for (const target of [
      listbox,
      screen.getByRole("option", { name: /Alpha/ }),
      document,
      window,
    ]) {
      target.dispatchEvent(new Event("scroll"));
      expect(screen.queryByRole("listbox")).toBeTruthy();
    }

    fireEvent(window, new Event("resize"));
    flush();
    expect(screen.queryByRole("listbox")).toBeTruthy();
  });

  it("closes once the trigger leaves the viewport", async () => {
    render(() => (
      <DenSelect
        data-testid="preset"
        aria-label="Preset"
        options={OPTIONS}
        value="alpha"
      />
    ));
    const trigger = screen.getByTestId("preset");
    fireEvent.click(trigger);
    flush();
    expect(screen.getByRole("listbox")).toBeTruthy();

    trigger.getBoundingClientRect = () =>
      ({ top: -80, bottom: -40, left: 0, width: 120, height: 40 }) as DOMRect;
    document.dispatchEvent(new Event("scroll"));

    await waitFor(() => expect(screen.queryByRole("listbox")).toBeNull());
  });

  it("ignores IME composition keys on trigger and open listbox", async () => {
    const onValueChange = vi.fn();
    render(() => (
      <DenSelect
        data-testid="preset"
        aria-label="Preset"
        options={[
          { value: "alpha", label: "Alpha" },
          { value: "beta", label: "Beta" },
          { value: "gamma", label: "Gamma" },
        ]}
        value="alpha"
        onValueChange={onValueChange}
      />
    ));
    const trigger = screen.getByTestId("preset");

    for (const composition of [{ isComposing: true }, { keyCode: 229 }]) {
      fireEvent.keyDown(trigger, { key: " ", ...composition });
      fireEvent.keyDown(trigger, { key: "Enter", ...composition });
      fireEvent.keyDown(trigger, { key: "ArrowDown", ...composition });
      fireEvent.keyDown(trigger, { key: "b", ...composition });
      flush();
      expect(screen.queryByRole("listbox")).toBeNull();
    }

    fireEvent.click(trigger);
    flush();
    const listbox = screen.getByRole("listbox");
    await waitFor(() => expect(document.activeElement).toBe(listbox));

    fireEvent.keyDown(listbox, { key: "ArrowDown" });
    flush();

    for (const composition of [{ isComposing: true }, { keyCode: 229 }]) {
      fireEvent.keyDown(listbox, { key: "Enter", ...composition });
      fireEvent.keyDown(listbox, { key: " ", ...composition });
      fireEvent.keyDown(listbox, { key: "Escape", ...composition });
      flush();
      expect(screen.getByRole("listbox")).toBe(listbox);
      expect(onValueChange).not.toHaveBeenCalled();
    }

    fireEvent.keyDown(listbox, { key: "Enter" });
    flush();
    expect(onValueChange).toHaveBeenCalledExactlyOnceWith("beta");
    expect(screen.queryByRole("listbox")).toBeNull();
  });

  it("follows the active option identity across same-length live reorders", async () => {
    const [options, setOptions] = createSignal([
      { value: "alpha", label: "Alpha" },
      { value: "beta", label: "Beta" },
      { value: "gamma", label: "Gamma" },
    ]);
    const onValueChange = vi.fn();

    render(() => (
      <DenSelect
        data-testid="preset"
        aria-label="Preset"
        options={options()}
        value="alpha"
        onValueChange={onValueChange}
      />
    ));

    fireEvent.click(screen.getByTestId("preset"));
    flush();
    const listbox = screen.getByRole("listbox");
    await waitFor(() => expect(document.activeElement).toBe(listbox));

    fireEvent.keyDown(listbox, { key: "ArrowDown" });
    flush();
    expect(
      document
        .getElementById(listbox.getAttribute("aria-activedescendant") ?? "")
        ?.getAttribute("data-value"),
    ).toBe("beta");

    setOptions([
      { value: "beta", label: "Beta" },
      { value: "gamma", label: "Gamma" },
      { value: "alpha", label: "Alpha" },
    ]);
    flush();

    const activeDesc = listbox.getAttribute("aria-activedescendant");
    expect(activeDesc).toBeTruthy();
    const activeEl = document.getElementById(activeDesc!);
    expect(activeEl?.getAttribute("data-value")).toBe("beta");
    expect(activeEl?.classList.contains("den-select__option--active")).toBe(true);
    expect(document.activeElement).toBe(listbox);

    fireEvent.keyDown(listbox, { key: "Enter" });
    flush();
    expect(onValueChange).toHaveBeenCalledExactlyOnceWith("beta");
  });

  it("scrolls the retained active option back into view after a live reorder moves it offscreen", async () => {
    const [options, setOptions] = createSignal([
      { value: "alpha", label: "Alpha" },
      { value: "beta", label: "Beta" },
      { value: "gamma", label: "Gamma" },
      { value: "delta", label: "Delta" },
    ]);

    render(() => (
      <DenSelect
        data-testid="preset"
        aria-label="Preset"
        options={options()}
        value="alpha"
      />
    ));

    fireEvent.click(screen.getByTestId("preset"));
    flush();
    const listbox = screen.getByRole("listbox");
    const viewport = listbox.querySelector<HTMLElement>(".den-scrollport__viewport")!;
    viewport.scrollTop = 0;
    viewport.getBoundingClientRect = () =>
      ({ top: 0, bottom: 80, left: 0, right: 200, width: 200, height: 80, x: 0, y: 0, toJSON: () => ({}) }) as DOMRect;
    await waitFor(() => expect(document.activeElement).toBe(listbox));

    fireEvent.keyDown(listbox, { key: "ArrowDown" });
    flush();
    await Promise.resolve();
    await Promise.resolve();
    expect(viewport.scrollTop).toBe(0);
    expect(
      document
        .getElementById(listbox.getAttribute("aria-activedescendant") ?? "")
        ?.getAttribute("data-value"),
    ).toBe("beta");

    setOptions([
      { value: "alpha", label: "Alpha" },
      { value: "gamma", label: "Gamma" },
      { value: "delta", label: "Delta" },
      { value: "beta", label: "Beta" },
    ]);
    flush();

    const movedBeta = viewport.querySelector<HTMLElement>('[data-option-index="3"]')!;
    expect(movedBeta.getAttribute("data-value")).toBe("beta");
    movedBeta.getBoundingClientRect = () =>
      ({ top: 120, bottom: 160, left: 0, right: 200, width: 200, height: 40, x: 0, y: 120, toJSON: () => ({}) }) as DOMRect;

    await waitFor(() => expect(viewport.scrollTop).toBe(80));
  });

  it("does not scroll when pointer moves onto a partly visible option", async () => {
    render(() => (
      <DenSelect
        data-testid="preset"
        aria-label="Preset"
        options={[
          { value: "alpha", label: "Alpha" },
          { value: "beta", label: "Beta" },
          { value: "gamma", label: "Gamma" },
        ]}
        value="alpha"
      />
    ));

    fireEvent.click(screen.getByTestId("preset"));
    flush();
    const listbox = screen.getByRole("listbox");
    const viewport = listbox.querySelector<HTMLElement>(".den-scrollport__viewport")!;
    viewport.scrollTop = 0;
    viewport.getBoundingClientRect = () =>
      ({ top: 0, bottom: 80, left: 0, right: 200, width: 200, height: 80, x: 0, y: 0, toJSON: () => ({}) }) as DOMRect;
    await waitFor(() => expect(document.activeElement).toBe(listbox));

    const partlyHidden = viewport.querySelector<HTMLElement>('[data-option-index="2"]')!;
    partlyHidden.getBoundingClientRect = () =>
      ({ top: 60, bottom: 110, left: 0, right: 200, width: 200, height: 50, x: 0, y: 60, toJSON: () => ({}) }) as DOMRect;

    fireEvent.pointerMove(partlyHidden);
    flush();
    await Promise.resolve();
    await Promise.resolve();

    expect(
      document
        .getElementById(listbox.getAttribute("aria-activedescendant") ?? "")
        ?.getAttribute("data-value"),
    ).toBe("gamma");
    expect(viewport.scrollTop).toBe(0);
  });

  it("reconciles active descendant when options shrink or the highlighted option becomes disabled", async () => {
    const [options, setOptions] = createSignal<
      Array<{ value: string; label: string; disabled?: boolean }>
    >([
      { value: "alpha", label: "Alpha" },
      { value: "beta", label: "Beta" },
      { value: "gamma", label: "Gamma" },
    ]);
    const onValueChange = vi.fn();

    render(() => (
      <DenSelect
        data-testid="preset"
        aria-label="Preset"
        options={options()}
        value="alpha"
        onValueChange={onValueChange}
      />
    ));

    fireEvent.click(screen.getByTestId("preset"));
    flush();
    const listbox = screen.getByRole("listbox");
    await waitFor(() => expect(document.activeElement).toBe(listbox));

    // Highlight beta, then disable beta in place
    fireEvent.keyDown(listbox, { key: "ArrowDown" });
    flush();
    setOptions([
      { value: "alpha", label: "Alpha" },
      { value: "beta", label: "Beta", disabled: true },
      { value: "gamma", label: "Gamma" },
    ]);
    flush();

    const afterDisable = document.getElementById(
      listbox.getAttribute("aria-activedescendant") ?? "",
    );
    expect(afterDisable?.getAttribute("data-value")).toBe("alpha");
    expect(
      screen
        .getByTestId("preset-option-beta")
        .classList.contains("den-select__option--active"),
    ).toBe(false);

    // Move to gamma, then shrink list to only [delta]
    fireEvent.keyDown(listbox, { key: "End" });
    flush();
    expect(
      document
        .getElementById(listbox.getAttribute("aria-activedescendant") ?? "")
        ?.getAttribute("data-value"),
    ).toBe("gamma");

    setOptions([{ value: "delta", label: "Delta" }]);
    flush();
    const afterShrink = document.getElementById(
      listbox.getAttribute("aria-activedescendant") ?? "",
    );
    expect(afterShrink?.getAttribute("data-value")).toBe("delta");
    expect(document.activeElement).toBe(listbox);

    fireEvent.keyDown(listbox, { key: "Enter" });
    flush();
    expect(onValueChange).toHaveBeenCalledExactlyOnceWith("delta");
  });

  it("clears active descendant and keeps focus reachable when all options are disabled", async () => {
    const [options, setOptions] = createSignal<
      Array<{ value: string; label: string; disabled?: boolean }>
    >([
      { value: "alpha", label: "Alpha" },
      { value: "beta", label: "Beta" },
    ]);
    const onValueChange = vi.fn();

    render(() => (
      <DenSelect
        data-testid="preset"
        aria-label="Preset"
        options={options()}
        value="alpha"
        onValueChange={onValueChange}
      />
    ));

    const trigger = screen.getByTestId("preset");
    fireEvent.click(trigger);
    flush();
    const listbox = screen.getByRole("listbox");
    await waitFor(() => expect(document.activeElement).toBe(listbox));

    setOptions([
      { value: "alpha", label: "Alpha", disabled: true },
      { value: "beta", label: "Beta", disabled: true },
    ]);
    flush();

    expect(listbox.getAttribute("aria-activedescendant")).toBeNull();
    expect(document.querySelector(".den-select__option--active")).toBeNull();
    expect(document.activeElement).toBe(listbox);

    fireEvent.keyDown(listbox, { key: "ArrowDown" });
    fireEvent.keyDown(listbox, { key: "Enter" });
    flush();
    expect(onValueChange).not.toHaveBeenCalled();
    expect(screen.getByRole("listbox")).toBe(listbox);

    fireEvent.keyDown(listbox, { key: "Escape" });
    flush();
    expect(screen.queryByRole("listbox")).toBeNull();
    await waitFor(() => expect(document.activeElement).toBe(trigger));

    // Reopening when all options are already disabled keeps focus reachable with no active descendant
    fireEvent.click(trigger);
    flush();
    const reopened = screen.getByRole("listbox");
    await waitFor(() => expect(document.activeElement).toBe(reopened));
    expect(reopened.getAttribute("aria-activedescendant")).toBeNull();
    fireEvent.keyDown(reopened, { key: "Escape" });
    flush();
    await waitFor(() => expect(document.activeElement).toBe(trigger));
  });

  it("skips negative-tabindex and inert elements on Tab and lets the browser move on at the end", async () => {
    render(() => (
      <div>
        <DenSelect
          data-testid="preset"
          aria-label="Preset"
          options={OPTIONS}
          value="alpha"
        />
        <button type="button" tabindex={-1} data-testid="skip-neg">
          Skip neg
        </button>
        <div inert>
          <button type="button" data-testid="skip-inert">
            Skip inert
          </button>
        </div>
        <button type="button" data-testid="next-valid">
          Next valid
        </button>
      </div>
    ));

    const trigger = screen.getByTestId("preset");
    const nextValid = screen.getByTestId("next-valid");
    fireEvent.click(trigger);
    flush();
    const listbox = screen.getByRole("listbox");
    await waitFor(() => expect(document.activeElement).toBe(listbox));

    const tabIntoNext = new KeyboardEvent("keydown", {
      key: "Tab",
      bubbles: true,
      cancelable: true,
    });
    listbox.dispatchEvent(tabIntoNext);
    flush();
    expect(tabIntoNext.defaultPrevented).toBe(true);
    await waitFor(() => expect(document.activeElement).toBe(nextValid));

    // When the trigger is the last focusable element, Tab closes without preventing browser focus movement.
    nextValid.remove();
    fireEvent.click(trigger);
    flush();
    const listboxAtEnd = screen.getByRole("listbox");
    await waitFor(() => expect(document.activeElement).toBe(listboxAtEnd));

    const tabAtEnd = new KeyboardEvent("keydown", {
      key: "Tab",
      bubbles: true,
      cancelable: true,
    });
    listboxAtEnd.dispatchEvent(tabAtEnd);
    flush();
    expect(screen.queryByRole("listbox")).toBeNull();
    expect(tabAtEnd.defaultPrevented).toBe(false);
  });
});
