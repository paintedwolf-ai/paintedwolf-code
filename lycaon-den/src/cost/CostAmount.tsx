import { Show, createMemo } from "solid-js";
import type { CostSummary } from "../api/types.ts";
import { COST_ESTIMATE_COVERAGE } from "../api/vocab.generated.ts";
import { estimateView, joinReasons } from "./cost-format.ts";

type Props = {
  summary: CostSummary;
  /** Text shown in the amount slot when nothing is priced. */
  unpricedText: string;
  /** Test id for the amount slot; the coverage mark takes `${testId}-coverage`. */
  testId?: string;
};

/** Coverage renders beside the amount. */
export function CostAmount(props: Props) {
  const view = createMemo(() => estimateView(props.summary));
  return (
    <span class="den-cost-amount" data-coverage={view().coverage}>
      <span data-testid={props.testId}>{view().amount ?? props.unpricedText}</span>
      <Show when={view().coverage === COST_ESTIMATE_COVERAGE.LOWER_BOUND}>
        <span
          class="den-status-mark"
          data-tone="warning"
          data-testid={props.testId ? `${props.testId}-coverage` : undefined}
          data-tip={view().reasons.length > 0 ? `Actual charges may be higher: ${joinReasons(view().reasons)}` : "Actual charges may be higher"}
        >
          {view().qualifier}
        </span>
      </Show>
    </span>
  );
}
