import { omit } from "solid-js";
import type { JSX } from "@solidjs/web";
import { cn } from "../../shared/cn.ts";
import { nativeControlAttributes, type WithBooleanAria } from "./native-control-attributes.ts";

export type DenButtonVariant =
  | "primary"
  | "secondary"
  | "ghost"
  | "danger"
  | "link"
  | "icon"
  /** Emphasized approval rejection. */
  | "no";

type NativeButtonProps = JSX.ButtonHTMLAttributes<HTMLButtonElement>;

type Props = {
  variant: DenButtonVariant;
  compact?: boolean;
  class?: string;
  classList?: Record<string, boolean | undefined>;
} & Omit<WithBooleanAria<NativeButtonProps>, "class">;

const VARIANT_CLASS: Record<DenButtonVariant, string> = {
  primary: "btn-primary",
  secondary: "btn-secondary",
  ghost: "btn-ghost",
  danger: "btn-danger",
  link: "btn-link",
  icon: "btn-icon",
  no: "btn-no",
};

function variantClass(variant: DenButtonVariant, compact?: boolean): string {
  return variant === "primary" && compact
    ? "btn-primary-compact"
    : cn(VARIANT_CLASS[variant], compact && "btn-compact");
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
