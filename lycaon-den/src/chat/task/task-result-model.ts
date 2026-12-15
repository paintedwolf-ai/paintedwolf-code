import type { Message } from "../../api/types.ts";
import { presentedToolName } from "../tool/presented-tool-name.ts";
import { MESSAGE_ROLE } from "../../api/vocab.generated.ts";
import { WORKER_DISPATCH_TOOLS } from "../tool/tool-presentation.generated.ts";

const WORKER_DISPATCH_TOOL_SET = new Set<string>(WORKER_DISPATCH_TOOLS);

/** The call that starts a worker, as opposed to one that messages a running worker. */
export function isWorkerDispatchTool(toolName: string): boolean {
  return WORKER_DISPATCH_TOOL_SET.has(presentedToolName(toolName));
}
export function taskJobIdFromToolMessage(msg: Message): string | undefined {
  if (msg.role !== MESSAGE_ROLE.TOOL) return undefined;
  const dispatch = msg.tool_result?.dispatch;
  return dispatch?.worker_id.trim() || undefined;
}

