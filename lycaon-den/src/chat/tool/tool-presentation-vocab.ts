import type {
  ToolActivityRole,
  ToolCardKind,
  ToolChatItem,
  ToolProgramActivity,
  ToolTitleFormat,
  ToolWatchRole,
} from "./tool-presentation.generated.ts";

export const TOOL_CARD_KIND = {
  COMMAND: "command",
  GENERIC: "generic",
  READ: "read",
  SKILL: "skill",
  WRITE: "write",
} as const satisfies Record<string, ToolCardKind>;

export const TOOL_CHAT_ITEM = {
  NOTE: "note",
  QUESTION: "question",
} as const satisfies Record<string, ToolChatItem>;

export const TOOL_PROGRAM_ACTIVITY_KIND = {
  FORM: "form",
  PLAIN: "plain",
} as const satisfies Record<string, ToolProgramActivity>;

export const TOOL_WATCH_ROLE = {
  CONTROL: "control",
  CREATE: "create",
  SOURCE: "source",
} as const satisfies Record<string, ToolWatchRole>;

export const TOOL_TITLE_FORMAT = {
  COMMAND_PIPELINE: "command_pipeline",
  PAGE_ACT: "page_act",
  PAIR: "pair",
  RECALL: "recall",
  WAIT: "wait",
} as const satisfies Record<string, ToolTitleFormat>;

export const TOOL_ACTIVITY_ROLE = {
  AUTOMATED_TEST: "automated_test",
  COMMAND: "command",
  COORDINATION: "coordination",
  ENDPOINT: "endpoint",
  INSPECTION: "inspection",
  INTERFACE_TEST: "interface_test",
  INVESTIGATION: "investigation",
  MUTATION: "mutation",
  PROCESS: "process",
  RESEARCH: "research",
  SECURITY_SCAN: "security_scan",
} as const satisfies Record<string, ToolActivityRole>;
