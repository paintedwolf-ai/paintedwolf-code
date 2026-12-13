import { expect, type APIRequestContext } from "@playwright/test";
import type { CheckpointListResponse, SessionTranscriptPage, ToolApprovalApproveBody, ToolResult } from "../../src/api/types.ts";
import { apiJson } from "../helpers.ts";

/** Settles one manual command, answering each of its approval cards with the recommended option. */
export async function settleOutsideCommand(
  request: APIRequestContext,
  sessionId: string,
  callId: string,
  requiredReason?: "outside_roots_read" | "outside_roots_write",
): Promise<ToolResult> {
  const approved = new Set<string>();
  let answeredRequiredReason = false;
  let result: ToolResult | undefined;
  await expect.poll(async () => {
    const transcript = await apiJson<SessionTranscriptPage>(request, "GET", `/v1/sessions/${sessionId}/messages`);
    result = transcript.messages.find((message) => message.tool_result?.tool_call_id === callId)?.tool_result;
    if (result) return true;
    const pending = await apiJson<CheckpointListResponse>(request, "GET", `/v1/sessions/${sessionId}/checkpoints?kind=tool_approval`);
    for (const checkpoint of pending.checkpoints) {
      const plan = checkpoint.tool_approval?.plan;
      if (checkpoint.status !== "pending" || approved.has(checkpoint.id) || checkpoint.tool_approval?.tool_call_id !== callId || !plan?.recommended_option_id) continue;
      expect(plan.subject.kind).not.toBe("host_execution");
      const answer: ToolApprovalApproveBody = {
        kind: "tool_approval",
        action: "approve",
        option_id: plan.recommended_option_id,
      };
      // Rung zero grants exactly the requested path for each subject.
      if (plan.path_subjects?.length) answer.path_rungs = plan.path_subjects.map(() => 0);
      await apiJson(request, "POST", `/v1/sessions/${sessionId}/checkpoints/${checkpoint.id}`, answer);
      approved.add(checkpoint.id);
      if (requiredReason && plan.reasons.includes(requiredReason)) answeredRequiredReason = true;
    }
    return false;
  }, { timeout: 60_000 }).toBe(true);
  if (requiredReason) expect(answeredRequiredReason, requiredReason).toBe(true);
  expect(result?.outcome, result?.content).toBe("completed");
  return result!;
}
