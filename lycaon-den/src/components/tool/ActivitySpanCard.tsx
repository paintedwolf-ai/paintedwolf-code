import { Match, Show, Switch, createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import type { JSX } from "@solidjs/web";
import { activitySpanEnterFadeKey, useTranscriptEntry } from "../../chat/transcript/presentation/transcript-entry.ts";
import {
  TranscriptDisclosurePanel,
  TranscriptDisclosureShell,
  TranscriptDisclosureToggle,
  useTranscriptDisclosure,
} from "../../chat/transcript/presentation/transcript-disclosure.tsx";
import { transcriptDisclosureKey, type TranscriptDisclosureKey } from "../../chat/transcript/presentation/transcript-disclosure-key.ts";
import { pinnedRevealTool } from "../../chat/transcript/presentation/transcript-reveal.ts";
import type { LycaonClient } from "../../api/client.ts";
import { subscribeBackgroundProcessStore } from "../../chat/tool/background-process-store.ts";
import type { ToolPartView } from "../../chat/tool/tool-part-model.ts";
import { createActivitySpanAccordion, ActivitySpanAccordionProvider } from "../../chat/tool/activity-span-accordion.ts";
import { createPacedValue } from "../../ui/paced-value.ts";
import { activitySpanSummary } from "../../chat/tool/activity-span-summary.ts";
import { activitySpanEntryKey, type ActivitySpanEntry } from "../../chat/transcript/projection/transcript-item-model.ts";
import { bindFindRevealHost } from "../../find/use-findable-view.ts";
import { formatSentenceCase } from "../../format/format-sentence-case.ts";
import { verboseModePref } from "../../settings/system/debug-prefs.ts";
import { IndexWarmingChicklet } from "../transcript/IndexWarmingChicklet.tsx";
import { TurnLoadCard } from "./TurnLoadCard.tsx";
import { VirtualCardList } from "../primitives/VirtualCardList.tsx";
import { searchToolPart, TOOL_CONTENT_REVEAL_EVENT, toolPartFindCorpus } from "../../chat/tool/tool-part-find.ts";
import { findController } from "../../find/find-controller.ts";
import { bindVirtualListFind, type VirtualListMatch } from "../../find/virtual-list-find.ts";
import { findMatchingActivityToolEntry, formatActivityCountChip } from "../../chat/tool/activity-span-presentation.ts";

export type ActivitySpanCardProps = {
  label: string;
  activeHeadline?: string;
  sequence?: string;
  entries: readonly ActivitySpanEntry[];
  sessionId?: string;
  client?: LycaonClient | null;
  entryKey?: string;
  disclosureKey?: TranscriptDisclosureKey;
  chrome?: "card" | "section";
  toolCallIds?: string;
  waitCount?: number;
  running?: boolean;
  renderToolEntry: (part: () => ToolPartView) => JSX.Element;
};

function ActivitySpanToolEntryRow(props: {
  entry: () => ActivitySpanEntry;
  renderToolEntry: (part: () => ToolPartView) => JSX.Element;
}) {
  const part = (): ToolPartView => {
    const entry = props.entry();
    if (entry.kind !== "tool") {
      throw new Error("activity span entry kind flipped under stable key");
    }
    return entry.part;
  };
  return <>{props.renderToolEntry(part)}</>;
}

function ActivitySpanWarmingEntryRow(props: {
  entry: () => ActivitySpanEntry;
  sessionId?: string;
}) {
  const warming = () => {
    const entry = props.entry();
    if (entry.kind !== "index_warming") {
      throw new Error("activity span entry kind flipped under stable key");
    }
    return entry;
  };
  const entryKey = untrack(() => warming().key, false);
  return (
    <IndexWarmingChicklet
      meta={warming().meta}
      sessionId={props.sessionId}
      entryKey={entryKey}
    />
  );
}

function ActivitySpanTurnLoadEntryRow(props: {
  entry: () => ActivitySpanEntry;
  sessionId?: string;
}) {
  const row = () => {
    const entry = props.entry();
    if (entry.kind !== "turn_load") {
      throw new Error("activity span entry kind flipped under stable key");
    }
    return entry.row;
  };
  return <TurnLoadCard row={row()} sessionId={props.sessionId} />;
}

function ActivitySpanEntryRow(props: {
  entry: () => ActivitySpanEntry;
  sessionId?: string;
  renderToolEntry: (part: () => ToolPartView) => JSX.Element;
}) {
  // Stable row keys preserve card state across stream updates.
  return (
    <Switch
      fallback={
        <ActivitySpanWarmingEntryRow
          entry={props.entry}
          sessionId={props.sessionId}
        />
      }
    >
      <Match when={props.entry().kind === "tool"}>
        <ActivitySpanToolEntryRow
          entry={props.entry}
          renderToolEntry={props.renderToolEntry}
        />
      </Match>
      <Match when={props.entry().kind === "turn_load"}>
        <ActivitySpanTurnLoadEntryRow
          entry={props.entry}
          sessionId={props.sessionId}
        />
      </Match>
    </Switch>
  );
}

export function ActivitySpanCard(props: ActivitySpanCardProps) {
  const entries = () => props.entries;
  const asSection = () => props.chrome === "section";
  const label = () => props.activeHeadline?.trim() || formatSentenceCase(props.label);
  const { bindTranscriptEntry } = useTranscriptEntry(() => {
    const key = props.entryKey?.trim();
    if (!key) return { sessionId: props.sessionId, skipFade: asSection() };
    return { sessionId: props.sessionId, entryKey: activitySpanEnterFadeKey(key), skipFade: asSection() };
  });
  const disclosure = useTranscriptDisclosure(() => {
    if (props.disclosureKey) return props.disclosureKey;
    const key = props.entryKey?.trim();
    return key ? transcriptDisclosureKey.activitySpan(key) : undefined;
  });
  const { open, onToggleClick, revealTemporarily } = disclosure;
  const accordion = createActivitySpanAccordion();
  const [findToolKey, setFindToolKey] = createSignal<string>();
  let revealRow: ((key: string) => void) | undefined;
  let restoreFind: (() => void) | undefined;

  const pinnedEntryKey = createMemo(() => {
    const pinned = pinnedRevealTool();
    if (!pinned || (props.sessionId && pinned.sessionId !== props.sessionId)) return undefined;
    return findMatchingActivityToolEntry(entries(), pinned.toolCallId, pinned.path)?.part.id;
  });

  createEffect(
    () => open() ? pinnedEntryKey() : undefined,
    (key) => { if (key) untrack(() => revealRow?.(key), false); },
  );

  const revealTool = (toolCallId: string, match: VirtualListMatch, entryPartId?: string) => {
    const entry =
      (entryPartId
        ? entries().find(
            (candidate): candidate is Extract<ActivitySpanEntry, { kind: "tool" }> =>
              candidate.kind === "tool" && candidate.part.id === entryPartId,
          )
        : undefined) ?? findMatchingActivityToolEntry(entries(), toolCallId);
    if (!entry) return;
    restoreFind?.();
    restoreFind = revealTemporarily();
    setFindToolKey(entry.part.id);
    revealRow?.(entry.part.id);
    queueMicrotask(() =>
      hostEl()
        ?.querySelector(`[data-tool-part-id="${CSS.escape(entry.part.id)}"]`)
        ?.dispatchEvent(
          new CustomEvent(TOOL_CONTENT_REVEAL_EVENT, { detail: { ...match, toolCallId } }),
        ),
    );
  };
  const [hostEl, setHostEl] = createSignal<HTMLElement | null>(null);
  createEffect(
    () => [findController.query(), findController.isOpen()] as const,
    () => {
      restoreFind?.();
      restoreFind = undefined;
      setFindToolKey(undefined);
    },
  );
  onCleanup(() => restoreFind?.());
  createEffect(hostEl, (host) => {
    if (!host) return;
    const reveal = (event: Event) => {
      const match = (event as CustomEvent<VirtualListMatch>).detail;
      if (match.toolCallId) revealTool(match.toolCallId, match);
    };
    host.addEventListener(TOOL_CONTENT_REVEAL_EVENT, reveal);
    return () => host.removeEventListener(TOOL_CONTENT_REVEAL_EVENT, reveal);
  });
  const revealId = () => `activity-span-reveal:${disclosure.key ?? props.label}`;
  const collapsedToolCorpus = () =>
    entries().flatMap((entry) => (entry.kind === "tool" ? [toolPartFindCorpus(entry.part)] : [])).join("\n");
  bindFindRevealHost({
    id: revealId,
    hostEl,
    isCollapsed: () => !open(),
    revealForFind: revealTemporarily,
    collapsedCorpus: () => collapsedToolCorpus(),
    collapsedCorpusAnchor: hostEl,
  });
  // Retained output references are excluded from collapsedCorpus and searched via the host while closed.
  bindVirtualListFind({
    items: entries,
    host: () => hostEl() ?? undefined,
    enabled: () => !open(),
    ownsCorpus: false,
    search: (entry, query, sensitive, signal) =>
      entry.kind === "tool"
        ? searchToolPart(entry.part, props.sessionId, query, sensitive, signal, {
            referencesOnly: true,
            client: props.client,
          })
        : Promise.resolve([]),
    reveal: (index, match) => {
      const entry = entries()[index];
      if (entry?.kind === "tool") revealTool(match.toolCallId ?? entry.part.toolCallId, match, entry.part.id);
    },
  });
  const count = () => entries().length;
  const countChip = () => formatActivityCountChip(entries(), props.waitCount ?? 0, asSection());
  const announcedCount = () => formatActivityCountChip(entries(), props.waitCount ?? 0, true);
  const [processRevision, setProcessRevision] = createSignal(0);
  onCleanup(
    subscribeBackgroundProcessStore(
      () => setProcessRevision((n) => n + 1),
      () => ({ sessionId: props.sessionId, statusOnly: true }),
    ),
  );
  const summary = createMemo(() => {
    processRevision();
    return activitySpanSummary(entries(), {
      sessionId: props.sessionId,
      running: props.running,
      verboseMode: verboseModePref(),
    });
  });

  const running = createPacedValue(() => summary().status === "running", {
    identity: () => JSON.stringify([props.sessionId, props.entryKey]),
    immediate: () => summary().status === "error",
    minIntervalMs: 500,
    fadeOutMs: 120,
    fadeFrom: Boolean,
  });

  const singletonToolKey = () => {
    const entry = entries()[0];
    return count() === 1 && entry?.kind === "tool" ? entry.part.id : null;
  };
  const handleSummaryClick: JSX.EventHandler<HTMLButtonElement, MouseEvent> = (event) => {
    const expanding = !open();
    onToggleClick(event);
    const toolKey = singletonToolKey();
    if (expanding && toolKey) accordion.open(toolKey);
  };

  return (
    <TranscriptDisclosureShell
      disclosure={disclosure}
      ref={(el) => {
        bindTranscriptEntry(el);
        setHostEl(el);
      }}
      class={
        asSection()
          ? "den-activity-span den-activity-span--section den-transcript-disclosure-card"
          : "den-activity-span den-transcript-card den-transcript-disclosure-card"
      }
      data-testid="activity-span-card"
      data-chrome={asSection() ? "section" : "card"}
      data-tool={props.label}
      data-count={count()}
      data-status={summary().status}
      data-running-cue={running.value() ? (running.out() ? "leaving" : "visible") : undefined}
      data-tool-call-ids={props.toolCallIds || undefined}
    >
      <TranscriptDisclosureToggle
        disclosure={disclosure}
        onClick={handleSummaryClick}
        aria-label={[
          label(), summary().status === "error" ? "did not complete" : summary().status, announcedCount(),
          summary().failureCount > 0 ? `${summary().failureCount} did not complete` : null,
        ].filter(Boolean).join(", ")}
      >
        <span class={asSection() ? "den-activity-span-chicklet--section" : "den-activity-span-chicklet"}>
          <span class="den-activity-span-chip">
            <span class="den-activity-span-name">{label()}</span>
            <Show when={countChip()}>
              {(chip) => <span class="den-activity-span-count" data-testid="activity-span-count">{chip()}</span>}
            </Show>
            <Show when={summary().failureCount > 0}>
              <span class="den-activity-span-failed" data-testid="activity-span-failed">
                {summary().failureCount} did not complete
              </span>
            </Show>
          </span>
          <Show when={asSection() && props.sequence !== undefined}>
            <span class="den-activity-span-hint den-activity-span-hint--inline" data-tip={props.sequence || undefined} data-tip-when-clipped="">
              {props.sequence}
            </span>
          </Show>
          <Show when={running.value()}>
            <span class="den-activity-span-running" aria-hidden="true">Running</span>
          </Show>
          <span class={asSection() ? "den-disclosure-chevron" : "den-tool-chicklet-caret"} aria-hidden="true" />
          <Show when={!asSection() && props.sequence !== undefined}>
            <span class="den-activity-span-hint" data-tip={props.sequence || undefined} data-tip-when-clipped="">
              {props.sequence}
            </span>
          </Show>
        </span>
      </TranscriptDisclosureToggle>
      <TranscriptDisclosurePanel disclosure={disclosure} class="den-activity-span-items">
        <ActivitySpanAccordionProvider value={accordion}>
          <VirtualCardList
            threshold={100}
            scroll="ancestor"
            keepReadingPosition
            items={entries()}
            keyOf={activitySpanEntryKey}
            label="Actions"
            pinnedKeys={[accordion.activeKey(), findToolKey(), pinnedEntryKey()].filter((key): key is string => !!key)}
            onReveal={(value) => {
              revealRow = value;
            }}
            search={(entry, query, sensitive, signal) =>
              entry.kind === "tool" ? searchToolPart(entry.part, props.sessionId, query, sensitive, signal, { client: props.client }) : Promise.resolve([])
            }
            onFindReveal={(entry, match) => {
              if (entry.kind !== "tool") return;
              revealTool(match.toolCallId ?? entry.part.toolCallId, match, entry.part.id);
            }}
          >
            {(entry) => (
              <div class="den-activity-span-item" data-activity-entry-key={activitySpanEntryKey(entry())}>
                <ActivitySpanEntryRow
                  entry={entry}
                  sessionId={props.sessionId}
                  renderToolEntry={props.renderToolEntry}
                />
              </div>
            )}
          </VirtualCardList>
        </ActivitySpanAccordionProvider>
      </TranscriptDisclosurePanel>
    </TranscriptDisclosureShell>
  );
}
