import { omit, Show } from "solid-js";
import type { JSX } from "@solidjs/web";
import { cn } from "../../shared/cn.ts";
import { nativeControlAttributes, type WithBooleanAria } from "./native-control-attributes.ts";

type NativeInputProps = JSX.InputHTMLAttributes<HTMLInputElement>;

type ControlProps = {
  class?: string;
} & Omit<WithBooleanAria<NativeInputProps>, "type" | "class">;

type Props = ControlProps & {
  children?: JSX.Element;
  /** Applied to the input, not the label. */
  controlClass?: string;
};

export function DenCheckboxControl(props: ControlProps) {
  const rest = omit(props, "class");
  return (
    <input
      type="checkbox"
      class={cn("den-checkbox", props.class)}
      {...nativeControlAttributes<NativeInputProps>(rest)}
    />
  );
}

export function DenCheckbox(props: Props) {
  const rest = omit(props, "children", "class", "controlClass");
  return (
    <label class={cn("den-choice-label", props.class)}>
      <DenCheckboxControl class={props.controlClass} {...rest} />
      <Show when={props.children != null}>
        <span class="min-w-0">{props.children}</span>
      </Show>
    </label>
  );
}
