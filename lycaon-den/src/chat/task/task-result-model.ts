import type { Message } from "../../api/types.ts";
import { presentedToolName } from "../tool/presented-tool-name.ts";

export function isWorkerDispatchTool(toolName: string): boolean {
  return presentedToolName(toolName) === "task";
}
export function taskJobIdFromToolMessage(msg: Message): string | undefined {
  if (msg.role !== "tool") return undefined;
  const dispatch = msg.tool_result?.dispatch;
  return dispatch?.worker_id.trim() || undefined;
}

