import { Show, createEffect, createSignal } from "solid-js";
import {
  registerFocusRegion,
  releaseFocusRegion,
} from "../shortcuts/focus-region.ts";
import { chromeProps } from "../styling/ui-chrome.ts";
import { GOTO_LINE_BAR_ID } from "./command-bar-disclosure.ts";
import {
  closeGotoLine,
  gotoLineController,
  submitGotoLine,
} from "./goto-line-controller.ts";

export function GotoLineBar() {
  const [barEl, setBarEl] = createSignal<HTMLDivElement | undefined>(undefined, { ownedWrite: true });
  const [inputEl, setInputEl] = createSignal<HTMLInputElement | undefined>(undefined, { ownedWrite: true });
  const [value, setValue] = createSignal("");
  const [invalid, setInvalid] = createSignal(false);
  const focusClaim = {};

  createEffect(() => gotoLineController.state() ? barEl() : undefined, bar => {
    if (!bar) return;
    registerFocusRegion("find", bar, focusClaim);
    return () => releaseFocusRegion("find", focusClaim);
  });
  createEffect(
    () => ({ active: gotoLineController.state(), input: inputEl() }),
    ({ active, input }) => {
      if (!active || !input) return;
      setValue(String(active.target.currentLine));
      setInvalid(false);
      let current = true;
      queueMicrotask(() => {
        if (!current || !input.isConnected) return;
        input.focus({ preventScroll: true });
        input.select();
      });
      return () => { current = false; };
    },
  );

  const submit = () => {
    if (submitGotoLine(inputEl()?.value ?? value())) return;
    setInvalid(true);
    queueMicrotask(() => inputEl()?.focus({ preventScroll: true }));
  };

  return (
    <Show when={gotoLineController.state()} keyed>
      {(active) => (
        <div
          id={GOTO_LINE_BAR_ID}
          class="den-editor-command-bar den-editor-command-bar--goto"
          role="dialog"
          aria-label="Go to line"
          data-testid="goto-line-bar"
          {...chromeProps()}
          ref={setBarEl}
        >
          <label class="den-editor-command-bar__label" for="den-goto-line-input">
            Go to line
          </label>
          <input
            id="den-goto-line-input"
            ref={setInputEl}
            class="den-editor-command-bar__input den-input"
            type="text"
            autocomplete="off"
            spellcheck={false}
            value={value()}
            aria-invalid={invalid() ? "true" : "false"}
            aria-describedby={invalid() ? "den-goto-line-error" : undefined}
            data-testid="goto-line-input"
            onInput={(event) => {
              setValue(event.currentTarget.value);
              setInvalid(false);
            }}
            onKeyDown={(event) => {
              if (event.key === "Enter") {
                event.preventDefault();
                event.stopPropagation();
                submit();
              } else if (event.key === "Escape") {
                event.preventDefault();
                event.stopPropagation();
                closeGotoLine();
              }
            }}
          />
          <span class="den-editor-command-bar__count" aria-hidden="true">
            of {active.target.lineCount}
          </span>
          <button
            type="button"
            class="den-editor-command-bar__button den-editor-command-bar__primary"
            data-testid="goto-line-submit"
            onClick={submit}
          >
            Go
          </button>
          <button
            type="button"
            class="den-editor-command-bar__button den-editor-command-bar__close"
            aria-label="Close go to line"
            data-testid="goto-line-close"
            onClick={() => closeGotoLine()}
          >
            ×
          </button>
          <Show when={invalid()}>
            <span
              id="den-goto-line-error"
              class="den-editor-command-bar__error"
              role="status"
            >
              Enter a line number, such as 12 or 12:4.
            </span>
          </Show>
        </div>
      )}
    </Show>
  );
}
