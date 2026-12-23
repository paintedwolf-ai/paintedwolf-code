import type { WorkflowBoundaryMeta, WorkflowRun } from "../../api/types.ts";
import { BUILD_POSTURE_LABEL } from "../../workflow/workflows-drawer-model.ts";
import { isAmbientRootRun } from "../../workflow/workflow-run-stack.ts";
import { formatSentenceCase } from "../../format/format-sentence-case.ts";
import { WORKFLOW_BOUNDARY_KIND } from "../../api/vocab.generated.ts";

export interface WorkflowBoundaryView {
  key: string;
  messageId: string;
  label: string;
}

/** Format a workflow id for chat chrome (`security_survey` → `Security survey`). */
function workflowDisplayName(
  workflowId: string | undefined,
  run?: WorkflowRun,
): string {
  if (isAmbientRootRun(run)) return BUILD_POSTURE_LABEL;
  const id = (workflowId ?? run?.workflow_id ?? "").trim();
  if (!id) return "Workflow";
  return formatSentenceCase(id.replaceAll("-", "_"));
}

/** Human boundary label for chat — name + event only (no version/phase soup). */
export function workflowBoundaryLabel(
  meta: WorkflowBoundaryMeta | undefined,
  run?: WorkflowRun,
): string {
  const name = workflowDisplayName(meta?.workflow_id, run);
  // A row without its boundary event names the workflow and claims no transition.
  if (!meta) return name;
  const event = meta.event;
  switch (event) {
    case WORKFLOW_BOUNDARY_KIND.STARTED:
      return `${name} started`;
    case WORKFLOW_BOUNDARY_KIND.COMPLETED:
    case WORKFLOW_BOUNDARY_KIND.EXITED:
      return `${name} finished`;
    case WORKFLOW_BOUNDARY_KIND.CANCELED:
      return `${name} canceled`;
    case WORKFLOW_BOUNDARY_KIND.FAILED:
      return `${name} failed`;
    case WORKFLOW_BOUNDARY_KIND.INTERRUPTED:
      return `${name} interrupted`;
    case WORKFLOW_BOUNDARY_KIND.PAUSED:
      return `${name} paused`;
    // Parent yielded to a subroutine child — work continues; this is not a soft pause.
    case WORKFLOW_BOUNDARY_KIND.PAUSED_ON_CHILD:
      return `${name} waiting on nested work`;
    case WORKFLOW_BOUNDARY_KIND.RESUMED:
      return `${name} resumed`;
    default:
      event satisfies never;
      return name;
  }
}
