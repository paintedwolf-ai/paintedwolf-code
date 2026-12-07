import { createMemo, createSignal, onCleanup } from "solid-js";
import type { ActivityEvent, Message } from "../../api/types.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { ResolveProjectRoot } from "../../api/project-path.ts";
import type { TranscriptLayout } from "../../chat/transcript/layout/transcript-layout.ts";
import type { ToolPartView } from "../../chat/tool/tool-part-model.ts";
import { partAction, pendingAction } from "../../chat/action/part-action.ts";
import { commandActivityPart } from "../../chat/tool/command-activity-facts.ts";
import { subscribeBackgroundProcessStore } from "../../chat/tool/background-process-store.ts";
import {
  isPendingWaitPart,
  resolveBlockingHostPhaseLabel,
  terminalWaitDeliveryLabel,
  waitLeaseForCall,
} from "../../chat/session/wait-target-activity.ts";
import { ActionCard } from "../action/ActionCard.tsx";
import type { ToolBriefingSlots } from "./tool-briefing-slots.ts";
import { useActivityBriefingSlots } from "../../chat/tool/activity-briefing.tsx";

type Props = {
  part: ToolPartView;
  layout: TranscriptLayout;
  sessionId?: string;
  projectId?: string;
  client?: LycaonClient | null;
  rootRefs?: readonly ResolveProjectRoot[];
  messages?: readonly Message[];
  activities?: readonly ActivityEvent[];
  slots?: ToolBriefingSlots;
};

/** Every tool call renders as an ordinary action card. */
export function ToolPartCard(props: Props) {
  const [processRevision, setProcessRevision] = createSignal(0);
  onCleanup(
    subscribeBackgroundProcessStore(() => {
      setProcessRevision((n) => n + 1);
    }, () => ({ sessionId: props.sessionId, statusOnly: true })),
  );
  const part = () => (props.part.commandProgram ? commandActivityPart(props.part) : props.part);
  const defaultSlots = useActivityBriefingSlots({
    part,
    sessionId: () => (props.slots ? undefined : props.sessionId),
    projectId: () => (props.slots ? undefined : props.projectId),
  });
  const slots: ToolBriefingSlots = {
    get summary() { return (props.slots ?? defaultSlots).summary; },
    get evidence() { return (props.slots ?? defaultSlots).evidence; },
  };
  const waitOutcome = createMemo(() => {
    processRevision();
    const current = part();
    if (!isPendingWaitPart(current, props.activities)) return undefined;
    const hostPhase = resolveBlockingHostPhaseLabel(props.activities, props.sessionId);
    const lease = waitLeaseForCall(props.activities, current.toolCallId);
    return hostPhase ?? terminalWaitDeliveryLabel(lease);
  });
  const action = createMemo(() => {
    const current = part();
    const base = partAction(current) ?? pendingAction(current);
    const liveTitle = waitOutcome();
    if (!liveTitle) {
      return isPendingWaitPart(current, props.activities) ? { ...base, status: "running" as const } : base;
    }
    return {
      ...base,
      status: "running" as const,
      ran: { ...base.ran, text: liveTitle },
    };
  });
  return (
    <ActionCard part={part()} action={action()} liveOutcome={waitOutcome()} layout={props.layout} sessionId={props.sessionId}
      projectId={props.projectId} client={props.client} rootRefs={props.rootRefs} slots={slots} />
  );
}
