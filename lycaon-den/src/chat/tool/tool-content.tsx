import { createContext, useContext, type Accessor } from "solid-js";
import type { RetainedChatContentAccess } from "../transcript/content/chat-content-reader.ts";

type ToolContent = {
  identity: Accessor<{
    sessionId: string;
    messageId: string;
    toolCallId: string;
    projectId?: string;
    title?: string;
  }>;
  output: Accessor<RetainedChatContentAccess | undefined>;
  args: Accessor<RetainedChatContentAccess | undefined>;
  outputOffset: Accessor<number | undefined>;
  argsOffset: Accessor<number | undefined>;
  revealedCallId?: Accessor<string | undefined>;
};
const ToolContentContext = createContext<ToolContent | null>(null);
export const ToolContentProvider = ToolContentContext;
export const useToolContent = () => useContext(ToolContentContext) ?? undefined;
