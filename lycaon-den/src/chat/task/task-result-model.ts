import type { Message } from "../../api/types.ts";

export function isWorkerDispatchTool(toolName: string): boolean {
  const n = toolName.trim().toLowerCase();
  return n === "task" || n === "delegate_dispatch";
}
export function taskJobIdFromToolMessage(msg: Message): string | undefined {
  if (msg.role !== "tool") return undefined;
  const dispatch = msg.tool_result?.dispatch;
  return dispatch?.worker_id.trim() || undefined;
}

