// Keep accepting booleans for enumerated ARIA states at the Den boundary.
type BooleanAriaProps<Props> = {
  [Key in keyof Props as Key extends `aria-${string}`
    ? "true" | "false" extends Props[Key]
      ? string extends Props[Key] ? never : Key
      : never
    : never]: Props[Key] | boolean;
};

export type WithBooleanAria<Props> = Omit<Props, keyof BooleanAriaProps<Props>> & BooleanAriaProps<Props>;

export function nativeControlAttributes<Props extends object>(props: WithBooleanAria<Props>): Props {
  const attributes = { ...props };
  // The DOM spread treats boolean values as presence. ARIA states need text.
  for (const [name, value] of Object.entries(attributes)) {
    if (name.startsWith("aria-") && typeof value === "boolean") {
      Object.assign(attributes, { [name]: String(value) });
    }
  }
  return attributes as Props;
}
