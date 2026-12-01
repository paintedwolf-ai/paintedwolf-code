import { omit } from "solid-js";
import type { JSX } from "@solidjs/web";
import { cn } from "../../shared/cn.ts";
import { nativeControlAttributes, type WithBooleanAria } from "./native-control-attributes.ts";

type DenInputKind = "default" | "rules";
type NativeInputProps = JSX.InputHTMLAttributes<HTMLInputElement>;

type Props = {
  kind?: DenInputKind;
  class?: string;
  type?:
    | "date"
    | "datetime-local"
    | "email"
    | "month"
    | "password"
    | "search"
    | "tel"
    | "text"
    | "time"
    | "url"
    | "week";
} & Omit<WithBooleanAria<NativeInputProps>, "class" | "type">;

const KIND_CLASS: Record<DenInputKind, string> = {
  default: "den-input",
  rules: "den-rules-input",
};

export function DenInput(props: Props) {
  const rest = omit(props, "kind", "class", "type");
  const kind = () => props.kind ?? "default";
  return (
    <input
      type={props.type}
      class={cn(KIND_CLASS[kind()], props.class)}
      {...nativeControlAttributes<NativeInputProps>(rest)}
    />
  );
}
