import { extendTailwindMerge } from "tailwind-merge";

/** Authoritative map from DenButton variants to their @utility classes. */
export const BUTTON_VARIANT_CLASS = {
  primary: "btn-primary",
  secondary: "btn-secondary",
  ghost: "btn-ghost",
  danger: "btn-danger",
  link: "btn-link",
  icon: "btn-icon",
  /** Emphasized approval rejection. */
  no: "btn-no",
} as const;

export type DenButtonVariant = keyof typeof BUTTON_VARIANT_CLASS;

export const PRIMARY_COMPACT_BUTTON_CLASS = "btn-primary-compact";

export const BUTTON_MERGE_CLASSES: readonly string[] = [
  ...Object.values(BUTTON_VARIANT_CLASS),
  PRIMARY_COMPACT_BUTTON_CLASS,
];

/** Conflict-merge tuned for Den @utility recipes. */
export const twMerge = extendTailwindMerge({
  extend: {
    classGroups: {
      btn: [...BUTTON_MERGE_CLASSES],
      "den-control": ["den-input", "den-select", "den-rules-input"],
    },
  },
  // Den @utility class names are outside Tailwind's default class-group typings.
} as Parameters<typeof extendTailwindMerge>[0]);
