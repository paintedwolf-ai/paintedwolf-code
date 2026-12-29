import { bindVirtualListFind } from "../../find/virtual-list-find.ts";
import { Show, createEffect, createMemo, createSignal, onCleanup } from "solid-js";
import type { JSX } from "@solidjs/web";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import type { LycaonClient } from "../../api/client.ts";
import { createChatContentAccess } from "../../chat/transcript/content/chat-content-reader.ts";
import { bindChatContentFind } from "../../chat/transcript/content/chat-content-find.ts";
import { ToolContentProvider } from "../../chat/tool/tool-content.tsx";
import { TOOL_CONTENT_REVEAL_EVENT, searchToolPart, toolPartFindCorpus } from "../../chat/tool/tool-part-find.ts";
import { findController } from "../../find/find-controller.ts";
import { useTranscriptEntry } from "../../chat/transcript/presentation/transcript-entry.ts";
import {
  TranscriptDisclosurePanel,
  TranscriptDisclosureShell,
  useTranscriptDisclosure,
} from "../../chat/transcript/presentation/transcript-disclosure.tsx";
import { transcriptDisclosureKey } from "../../chat/transcript/presentation/transcript-disclosure-key.ts";
import { prepareBackgroundProcessOutput, subscribeBackgroundProcessStore } from "../../chat/tool/background-process-store.ts";
import { useActivitySpanAccordion } from "../../chat/tool/activity-span-accordion.ts";
import type {
  ToolPartStatus,
  ToolPartView,
} from "../../chat/tool/tool-part-model.ts";
import {
  toolCompletionLabel,
  toolSummaryFields,
  toolPartDisplayStatus,
} from "../../chat/tool/tool-part-model.ts";
import {
  bindFindableView,
  bindFindRevealHost,
} from "../../find/use-findable-view.ts";
import { useTranscriptViewport } from "../../chat/stream/transcript-viewport.tsx";
import { formatSentenceCase } from "../../format/format-sentence-case.ts";
import { catalogOwn, presentedToolName } from "../../chat/tool/presented-tool-name.ts";
import { TOOL_ACTION_LABELS } from "../../chat/tool/tool-presentation.generated.ts";

import { TranscriptChickletSummary } from "../transcript/TranscriptChickletSummary.tsx";
import type { ToolBriefingSlots } from "./tool-briefing-slots.ts";
import { BriefingEvidenceLink } from "../../briefing/BriefingSummary.tsx";

type Props = {
  part: ToolPartView;
  sessionId?: string;
  projectId?: string;
  client?: LycaonClient | null;
  testId?: string;
  /** Display name override for specialized cards. */
  name?: string;
  /** Optional one-line target shown muted on the row between name and outcome. */
  rowTarget?: string;
  /** Row outcome and status the card's descriptor states. */
  outcome?: string;
  status?: ToolPartStatus;
  /** Briefing placed around the card body; cards that place it themselves omit it. */
  slots?: ToolBriefingSlots;
  /** What the call ran, drawn first in the opened details. */
  target?: JSX.Element;
  children: JSX.Element;
};

function formatToolLabel(name: string): string {
  return catalogOwn(TOOL_ACTION_LABELS, presentedToolName(name)) ?? formatSentenceCase(name);
}

/** The status used by the row and its accessible label. */
function displayStatus(status: ToolPartStatus): "done" | "error" | "running" {
  return status === "completed" ? "done" : status;
}

export function ToolPartShell(props: Props) {
  const viewport = useTranscriptViewport();
  const { bindTranscriptEntry } = useTranscriptEntry(() => ({
    sessionId: props.sessionId,
    entryKey: props.part.id,
  }));
  const disclosure = useTranscriptDisclosure(() => transcriptDisclosureKey.tool(props.part.id));
  const { open, onToggleClick, applyOpen, revealTemporarily } = disclosure;
  createEffect(
    () => {
      if (!open()) return;
      const client = props.client ?? getLycaonClient();
      const sessionId = props.sessionId;
      // A silent job publishes no process event, so its card reads the job's state itself.
      const handle = props.part.process?.handle ?? props.part.commandActivity?.fact.job_handle;
      return client && sessionId && handle ? { client, sessionId, handle } : undefined;
    },
    (request) => {
      if (request) void prepareBackgroundProcessOutput(request.client, request.sessionId, request.handle).catch(() => {});
    },
  );
  // Process-exit SSE updates the mirror without rewriting the tool_result row.
  const [processRevision, setProcessRevision] = createSignal(0);
  onCleanup(
    subscribeBackgroundProcessStore(() => {
      setProcessRevision((n) => n + 1);
    }, () => ({ sessionId: props.sessionId, processId: props.part.process?.handle ?? props.part.commandActivity?.fact.job_handle, statusOnly: true })),
  );
  const summary = () => {
    processRevision();
    if (props.status) return { status: props.status, title: props.part.title ?? props.name ?? props.part.tool };
    const activity = props.part.commandActivity;
    if (!activity) return toolSummaryFields(props.part, props.sessionId);
    return { status: toolPartDisplayStatus(props.part, props.sessionId), title: activity.fact.subject };
  };
  const toolName = () => props.name?.trim() || props.part.commandActivity?.fact.label || props.part.tool;
  const toolLabel = () => formatToolLabel(toolName());
  const rowTarget = () => props.rowTarget?.trim() || "";
  // The spoken label carries the row target and full target once without duplicating either.
  const accessibleSummary = () => {
    const title = summary().title;
    const target = title !== toolName() && title !== toolLabel() ? title : "";
    const visualTarget = rowTarget();
    const distinctRowTarget =
      visualTarget &&
      visualTarget !== toolName() &&
      visualTarget !== toolLabel() &&
      visualTarget !== target &&
      !target.includes(visualTarget)
        ? visualTarget
        : "";
    const status = displayStatus(summary().status);
    return [toolLabel(), distinctRowTarget, target, completion(), status === "error" ? "did not complete" : status]
      .filter(Boolean)
      .join(", ");
  };
  const completion = () => { processRevision(); return props.outcome ?? toolCompletionLabel(props.part, props.sessionId); };
  const [hostEl, setHostEl] = createSignal<HTMLElement | null>(null);
  const [summaryEl, setSummaryEl] = createSignal<HTMLElement | null>(null);
  const findId = () =>
    `tool-body:${props.part.id}`;
  const revealId = () =>
    `tool-reveal:${props.part.id}`;

  // Activity-span membership stays fixed for this mount.
  const accordion = useActivitySpanAccordion();
  if (accordion) {
    createEffect(
      () => props.part.id,
      (key) => accordion.register({
        key,
        disclosureKey: transcriptDisclosureKey.tool(key),
        shell: hostEl,
        header: summaryEl,
        applyOpen,
      }),
    );
  }

  const [outputOffset, setOutputOffset] = createSignal<number>();
  const [revealedCallId, setRevealedCallId] = createSignal<string>();
  const [argsOffset, setArgsOffset] = createSignal<number>();
  let restoreContentFind: (() => void) | undefined;
  createEffect(
    () => [findController.query(), findController.isOpen()] as const,
    () => {
      restoreContentFind?.();
      restoreContentFind = undefined;
      setOutputOffset(undefined);
      setArgsOffset(undefined);
      setRevealedCallId(undefined);
    },
  );
  onCleanup(() => restoreContentFind?.());
  createEffect(hostEl, (host) => {
    if (!host) return;
    const reveal = (event: Event) => {
      const match = (event as CustomEvent<{ field?: string; from: number; toolCallId?: string }>).detail;
      restoreContentFind?.(); restoreContentFind = revealTemporarily();
      setRevealedCallId(match.toolCallId ?? props.part.toolCallId);
      if (match.field === "tool_output") setOutputOffset(match.from);
      if (match.field === "tool_args") setArgsOffset(match.from);
    };
    host.addEventListener(TOOL_CONTENT_REVEAL_EVENT, reveal);
    return () => host.removeEventListener(TOOL_CONTENT_REVEAL_EVENT, reveal);
  });
  const contentAccess = (field: "output" | "args") => createMemo(() => {
    if (props.part.commandActivity) return undefined;
    const client = props.client ?? getLycaonClient();
    const reference = field === "output" ? props.part.outputReference : props.part.argsReference;
    if (!client || !props.sessionId || !reference) return undefined;
    return createChatContentAccess({ client, sessionId: props.sessionId,
      messageId: field === "output" ? props.part.messageId : props.part.argsMessageId ?? props.part.assistantMessageId,
      reference,
    });
  });
  const outputAccess = contentAccess("output");
  const argsAccess = contentAccess("args");
  bindChatContentFind({ access: outputAccess, host: hostEl, collapsed: () => !open(), expand: revealTemporarily, reveal: match => { if ("offset" in match) { setRevealedCallId(props.part.toolCallId); setOutputOffset(match.offset); } } });
  bindChatContentFind({ access: argsAccess, host: hostEl, collapsed: () => !open(), expand: revealTemporarily, reveal: match => { if ("offset" in match) { setRevealedCallId(props.part.toolCallId); setArgsOffset(match.offset); } } });

  // Small unmounted bodies use the data corpus; retained bodies use host search.
  bindFindableView({
    id: findId,
    root: hostEl,
    enabled: () => !props.part.commandActivity,
    scrollMatchIntoView: (match) => {
      const node = match.range.startContainer;
      const element = node instanceof HTMLElement ? node : node.parentElement;
      if (element) viewport?.ensureVisible(element);
    },
  });
  bindFindRevealHost({
    id: revealId,
    hostEl,
    isCollapsed: () => !open(),
    revealForFind: revealTemporarily,
    collapsedCorpus: () => props.part.commandActivity ? "" : toolPartFindCorpus(props.part),
    collapsedCorpusAnchor: summaryEl,
  });

  bindVirtualListFind({
    items: () => [props.part], host: () => hostEl() ?? undefined,
    enabled: () => !!props.part.commandActivity,
    search: (part, query, sensitive, signal) => searchToolPart(part, props.sessionId, query, sensitive, signal, { client: props.client }),
    reveal: (_index, match) => hostEl()?.dispatchEvent(new CustomEvent(TOOL_CONTENT_REVEAL_EVENT, { detail: match })),
  });

  const handleSummaryClick: JSX.EventHandler<HTMLButtonElement, MouseEvent> = (
    event,
  ) => {
    // The accordion controls the paired row transition.
    if (accordion) accordion.toggle(props.part.id);
    else onToggleClick(event);
  };

  return (
    <TranscriptDisclosureShell
      disclosure={disclosure}
      ref={(el) => {
        bindTranscriptEntry(el);
        setHostEl(el);
      }}
      class="den-tool-part-card den-transcript-card den-transcript-disclosure-card den-tool-part"
      data-testid={props.testId ?? "tool-part-card"}
      data-tool={props.part.tool}
      data-command-activity={props.part.commandActivity ? "" : undefined}
      data-activity-mutate-path={props.part.commandActivity?.fact.subject ||
        (props.part.fileEdits?.length === 1 ? props.part.fileEdits[0]?.path : undefined)}
      data-tool-call-id={props.part.toolCallId}
      data-tool-part-id={props.part.id}
      data-invocation-owner={props.part.invocation?.owner}
      data-invocation-lifecycle={props.part.invocation?.lifecycle}
      data-invocation-status={props.part.invocation?.status}
      data-status={displayStatus(summary().status)}
      data-accordion-row={accordion ? "" : undefined}
    >
      <TranscriptChickletSummary
        disclosure={disclosure}
        ref={setSummaryEl}
        onClick={handleSummaryClick}
        label={accessibleSummary()}
        accordion={!!accordion}
      >
        <span class="den-tool-part-name">{toolLabel()}</span>
        <Show when={rowTarget()}>
          {(target) => (
            <span
              data-testid="tool-part-target"
              data-tip={target()}
              data-tip-when-clipped=""
              class="den-tool-part-target"
            >
              {target()}
            </span>
          )}
        </Show>
        <Show when={completion() || (summary().status === "running" ? "Running" : undefined)}>
          {(label) => <span data-testid="tool-part-completion" data-tip={label()} data-tip-when-clipped="" class="den-tool-part-outcome">{label()}</span>}
        </Show>
      </TranscriptChickletSummary>
      <TranscriptDisclosurePanel
        disclosure={disclosure}
        class="den-tool-part-card-body den-tool-part-body"
        data-testid="tool-part-body"
      >
        <ToolContentProvider value={{ output: outputAccess, args: argsAccess, outputOffset, argsOffset, revealedCallId,
          identity: () => ({ projectId: props.projectId, sessionId: props.sessionId ?? "", messageId: props.part.messageId,
            toolCallId: props.part.toolCallId ?? props.part.id, title: `${toolLabel()} · ${props.part.title ?? ""}` }),
        }}>
          <Show when={open()}>
            {props.target}
            {props.slots?.summary}
            {props.children}
            <Show when={props.slots?.evidence} keyed>{(evidence) => <nav class="den-activity-footer" aria-label="Activity records"><BriefingEvidenceLink reference={evidence} /></nav>}</Show>
          </Show>
        </ToolContentProvider>
      </TranscriptDisclosurePanel>
    </TranscriptDisclosureShell>
  );
}
