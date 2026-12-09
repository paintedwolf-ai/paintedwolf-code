import type { Message } from "../../api/types.ts";
import { sessionActivityFor } from "../../chat/session/session-activity.ts";
import type { ToolPartView } from "../../chat/tool/tool-part-model.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { ToolPartCard } from "../tool/ToolPartCard.tsx";
import { InvocationRenderingSlot } from "./InvocationRenderingSlot.tsx";

export function ActivityToolEntry(props: {
  part: ToolPartView;
  appStore?: AppStore;
  messages: Message[];
  sessionId?: string | null;
  projectId?: string;
  rootRefs?: readonly import("../../api/project-path.ts").ResolveProjectRoot[];
  client?: import("../../api/client.ts").LycaonClient | null;
}) {
  const sessionActivities = () =>
    props.appStore && props.sessionId
      ? Object.values(sessionActivityFor(props.appStore, props.sessionId).activities ?? {})
      : undefined;
  return (
    <>
      <ToolPartCard
        part={props.part}
        sessionId={props.sessionId ?? undefined}
        projectId={props.projectId}
        client={props.client}
        rootRefs={props.rootRefs}
        messages={props.messages}
        activities={sessionActivities()}
      />
      <InvocationRenderingSlot
        client={props.client}
        sessionId={props.sessionId}
        assistantMessageId={props.part.assistantMessageId}
        toolCallId={props.part.toolCallId}
        mirrorHolderSessionId={props.part.childSessionId}
      />
    </>
  );
}
