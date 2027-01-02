import { APPROVALS_COPY } from "../../settings/security/approvals-copy.ts";
import { classifyToolKind } from "../../chat/tool/tool-part-model.ts";
import { isFormProgramTool } from "../../chat/tool/tool-transcript-visibility.ts";
import {
  approvalCommand,
  approvalHeadline,
  approvalIdentity,
  approvalToolName,
  restoresVersion,
} from "../../chat/checkpoint/approval-display.ts";
import { checkpointKindKnown, type PendingCheckpoint } from "../../chat/checkpoint/checkpoint-model.ts";
import { APPROVAL_SUBJECT_KIND, CHECKPOINT_KIND } from "../../api/vocab.generated.ts";
import { TOOL_CARD_KIND } from "../../chat/tool/tool-presentation.generated.ts";

/** What the person decides on a content card. */
export function contentApplyAction(tool: string | undefined): string {
  const copy = APPROVALS_COPY.card.action;
  return restoresVersion(tool) ? copy.restoreVersion : copy.applyChanges;
}

/** Labels both queue rows and minimized cards. */
export function checkpointRowLabel(checkpoint: PendingCheckpoint): string {
  const copy = APPROVALS_COPY.card.action;
  const join = (action: string, subject?: string) => {
    const s = subject?.trim();
    return s ? `${action} · ${s}` : action;
  };
  if (!checkpointKindKnown(checkpoint.kind)) return copy.unknown;
  switch (checkpoint.kind) {
    case CHECKPOINT_KIND.CONTENT_APPLY:
      return join(contentApplyAction(checkpoint.content_apply?.tool), checkpoint.content_apply?.path);
    case CHECKPOINT_KIND.TOOL_APPROVAL: {
      if (checkpoint.tool_approval?.plan.subject.kind === APPROVAL_SUBJECT_KIND.SECRET) {
        return approvalIdentity(checkpoint.tool_approval);
      }
      const tool = approvalToolName(checkpoint.tool_approval);
      const isCommandProgram = Boolean(
        tool && classifyToolKind(tool) === TOOL_CARD_KIND.COMMAND && isFormProgramTool(tool),
      );
      const action =
        tool && !isCommandProgram ? copy.useTool(tool) : copy.runCommand;
      return join(
        action,
        approvalCommand(checkpoint.tool_approval) ||
          approvalHeadline(checkpoint.tool_approval),
      );
    }
  }
}
