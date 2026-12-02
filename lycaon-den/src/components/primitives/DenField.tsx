import { Show, omit } from "solid-js";
import type { JSX } from "@solidjs/web";
import { cn } from "../../shared/cn.ts";

type Props = {
  for?: string;
  label?: JSX.Element | string;
  hint?: string;
  hintId?: string;
  error?: string;
  class?: string;
  /** Settings registry anchor for a field that is one setting. */
  "data-setting-id"?: string;
  children: JSX.Element;
};

export function DenField(props: Props) {
  const rest = omit(props,
    "label",
    "hint",
    "hintId",
    "error",
    "class",
    "children",
  );
  return (
    <label class={cn("den-field", props.class)} {...rest}>
      <Show when={props.label != null}>{props.label}</Show>
      {props.children}
      <Show when={props.error}>
        <span class="den-field-error" role="alert">
          {props.error}
        </span>
      </Show>
      <Show when={!props.error && props.hint}>
        <span class="den-field-hint" id={props.hintId}>{props.hint}</span>
      </Show>
    </label>
  );
}
