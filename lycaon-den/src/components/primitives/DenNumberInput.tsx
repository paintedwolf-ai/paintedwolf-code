import { createEffect, omit } from "solid-js";
import type { JSX } from "@solidjs/web";
import { cn } from "../../shared/cn.ts";

type Props = {
  class?: string;
  /**
   * The field's number after each edit, or null once it is emptied. Text that
   * is not a number yet, such as a decimal point the locale reads differently,
   * reports nothing, so a half-typed value is never taken for zero.
   */
  onNumber?: (value: number | null) => void;
} & Omit<JSX.InputHTMLAttributes<HTMLInputElement>, "type" | "class">;

/**
 * A number field's value: its number, null when emptied, or undefined while the
 * text is not a number yet.
 */
export function fieldNumber(field: HTMLInputElement): number | null | undefined {
  if (field.validity.badInput) return undefined;
  if (field.value === "") return null;
  return Number.isFinite(field.valueAsNumber) ? field.valueAsNumber : undefined;
}

function formatPropValue(value: JSX.InputHTMLAttributes<HTMLInputElement>["value"]): string {
  if (value === undefined || value === null) return "";
  return Array.isArray(value) ? value.join(",") : String(value);
}

export function DenNumberInput(props: Props) {
  const rest = omit(props, "class", "onNumber", "onInput", "onBlur", "value", "ref");
  let inputEl: HTMLInputElement | undefined;

  const syncDomValue = (next: string, force: boolean) => {
    const el = inputEl;
    if (!el) return;
    if (!force && document.activeElement === el) {
      const current = fieldNumber(el);
      // Do not clobber a focused decimal draft, cleared field, or equivalent number.
      if (current === undefined || current === null) return;
      if (next !== "" && current === Number(next)) return;
    }
    if (el.value !== next) el.value = next;
  };

  createEffect(
    () => (props.value === undefined ? undefined : formatPropValue(props.value)),
    (next) => {
      if (next !== undefined) syncDomValue(next, false);
    },
  );

  const onInput: JSX.InputEventHandler<HTMLInputElement, InputEvent> = (event) => {
    const handler = props.onInput;
    if (typeof handler === "function") handler(event);
    else if (handler) handler[0](handler[1], event);
    const value = fieldNumber(event.currentTarget);
    if (value !== undefined) props.onNumber?.(value);
  };

  const onBlur: JSX.FocusEventHandler<HTMLInputElement, FocusEvent> = (event) => {
    const handler = props.onBlur;
    if (typeof handler === "function") handler(event);
    else if (handler) handler[0](handler[1], event);
    if (props.value !== undefined) syncDomValue(formatPropValue(props.value), true);
  };

  const setRef = (el: HTMLInputElement) => {
    inputEl = el;
    if (props.value !== undefined) el.value = formatPropValue(props.value);
    const forwarded = props.ref;
    if (typeof forwarded === "function") forwarded(el);
  };

  return (
    <span class={cn("den-number-input", props.class)}>
      <input
        ref={setRef}
        type="number"
        class="den-input den-number-input__field"
        {...rest}
        onInput={onInput}
        onBlur={onBlur}
      />
    </span>
  );
}
