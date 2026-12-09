import type { Message } from "../../api/types.ts";
import { isTaskToolName, type ToolPartView } from "../tool/tool-part-model.ts";

export function taskJobIdFromToolMessage(msg: Message): string | undefined {
  if (msg.role !== "tool") return undefined;
  const dispatch = msg.tool_result?.dispatch;
  return dispatch?.worker_id.trim() || undefined;
}

export function taskJobIdFromPart(part: ToolPartView): string | undefined {
  return part.jobId?.trim() || undefined;
}

export function isEnqueuedWorkerDispatchResult(
  toolName: string,
  resultMsg: Message | undefined,
): boolean {
  if (!isTaskToolName(toolName) || !resultMsg) return false;
  return taskJobIdFromToolMessage(resultMsg) != null;
}
