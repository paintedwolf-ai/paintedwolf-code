import { Match, Switch, createEffect, untrack } from "solid-js";
import { announce } from "../../platform/interaction/announcer.tsx";
import { APPROVALS_COPY } from "../../settings/security/approvals-copy.ts";
import { checkpointRowLabel } from "./checkpoint-row-label.ts";
import type { ApprovalCardProps } from "./approval-card-types.ts";
import { ToolApprovalBody } from "./ToolApprovalBody.tsx";
import { ContentApplyBody } from "./ContentApplyBody.tsx";
import { UnknownCheckpointBody } from "./UnknownCheckpointBody.tsx";

export function ApprovalCard(props: ApprovalCardProps) {
  const kind = () => props.checkpoint.kind;
  createEffect(() => true, () => untrack(() => {
    announce(`${APPROVALS_COPY.card.state.needsApproval}: ${checkpointRowLabel(props.checkpoint)}`);
  }, false));
  return (
    <Switch fallback={<UnknownCheckpointBody {...props} />}>
      <Match when={kind() === "tool_approval"}>
        <ToolApprovalBody {...props} />
      </Match>
      <Match when={kind() === "content_apply"}>
        <ContentApplyBody {...props} />
      </Match>
    </Switch>
  );
}
