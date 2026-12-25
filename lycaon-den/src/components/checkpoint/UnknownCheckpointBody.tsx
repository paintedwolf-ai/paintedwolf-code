import { APPROVALS_COPY } from "../../settings/security/approvals-copy.ts";
import { ShellCard, ShellHeader, useApprovalCollapse } from "./ApprovalShell.tsx";
import { checkpointRowLabel } from "./checkpoint-row-label.ts";
import type { ApprovalCardProps } from "./approval-card-types.ts";

/** A checkpoint kind this version cannot decide: shown as such, with no guessed body or actions. */
export function UnknownCheckpointBody(props: ApprovalCardProps) {
  const copy = APPROVALS_COPY.card;
  const collapse = useApprovalCollapse(props);
  return (
    <ShellCard
      testid="unknown-checkpoint-card"
      cardId={props.checkpoint.checkpointId}
      projectId={props.projectId}
      sessionId={props.sessionId ?? props.checkpoint.sessionId}
      inert={props.inert}
      decisionNotice={props.decisionNotice}
      collapse={collapse}
      peek={checkpointRowLabel(props.checkpoint)}
      header={<ShellHeader state={copy.state.needsApproval} action={copy.action.unknown} />}
    >
      <p class="den-settings-hint">{copy.unknownKind}</p>
    </ShellCard>
  );
}
