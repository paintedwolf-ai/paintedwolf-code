import { createPacedValue } from "../../ui/paced-value.ts";

export const THINKING_LABEL_HOLD_MS = 5000;

export type ThinkingLabelHoldOptions = {
  visible: () => boolean;
  resolveLabel: () => string;
  /** Host-measured progress is already throttled at its source. */
  immediate?: () => boolean;
  holdMs?: number;
};

export function createThinkingLabelHold(options: ThinkingLabelHoldOptions): () => string | undefined {
  const { value } = createPacedValue(
    () => options.visible() ? options.resolveLabel() : undefined,
    {
      visible: options.visible,
      immediate: options.immediate,
      sampleMs: options.holdMs ?? THINKING_LABEL_HOLD_MS,
    },
  );
  return () => options.visible() ? value() : undefined;
}
