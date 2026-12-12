import type { Message } from "../../api/types.ts";
import { presentedToolName } from "../tool/presented-tool-name.ts";

/** The call that starts a worker, as opposed to one that messages a running worker. */
export function isWorkerDispatchTool(toolName: string): boolean {
  return presentedToolName(toolName) === "task";
}
export function taskJobIdFromToolMessage(msg: Message): string | undefined {
  if (msg.role !== "tool") return undefined;
  const dispatch = msg.tool_result?.dispatch;
  return dispatch?.worker_id.trim() || undefined;
}

