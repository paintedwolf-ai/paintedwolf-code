import { omit } from "solid-js";
import type { JSX } from "@solidjs/web";
import { cn } from "../../shared/cn.ts";
import {
  BUTTON_VARIANT_CLASS,
  PRIMARY_COMPACT_BUTTON_CLASS,
  type DenButtonVariant,
} from "../../shared/tw-merge.ts";
import { nativeControlAttributes, type WithBooleanAria } from "./native-control-attributes.ts";

export type { DenButtonVariant };

type NativeButtonProps = JSX.ButtonHTMLAttributes<HTMLButtonElement>;

type Props = {
  variant: DenButtonVariant;
  compact?: boolean;
  class?: string;
  classList?: Record<string, boolean | undefined>;
} & Omit<WithBooleanAria<NativeButtonProps>, "class">;

function variantClass(variant: DenButtonVariant, compact?: boolean): string {
  return variant === "primary" && compact
    ? PRIMARY_COMPACT_BUTTON_CLASS
    : cn(BUTTON_VARIANT_CLASS[variant], compact && "btn-compact");
}

export function DenButton(props: Props) {
  const rest = omit(props, "variant", "compact", "class", "classList", "children");
  return (
    <button
      type="button"
      class={[cn(variantClass(props.variant, props.compact), props.class), props.classList]}
      {...nativeControlAttributes<NativeButtonProps>(rest)}
    >
      {props.children}
    </button>
  );
}
