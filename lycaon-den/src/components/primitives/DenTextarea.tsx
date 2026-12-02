import { omit } from "solid-js";
import type { JSX } from "@solidjs/web";
import { cn } from "../../shared/cn.ts";

type Props = {
  class?: string;
} & Omit<JSX.TextareaHTMLAttributes<HTMLTextAreaElement>, "class">;

/** A multi-line field on the same recipe as DenInput. */
export function DenTextarea(props: Props) {
  const rest = omit(props, "class");
  return <textarea class={cn("den-input", props.class)} {...rest} />;
}
