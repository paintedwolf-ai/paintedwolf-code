import { sessionActivityFor } from "../../../chat/session/session-activity.ts";
import { For, Match, Switch, createEffect, createSignal, untrack } from "solid-js";
import type { LycaonClient } from "../../../api/client.ts";
import type { ResolveProjectRoot } from "../../../api/project-path.ts";
import type { Message, WorkerTask } from "../../../api/types.ts";
import { useTranscriptViewport } from "../../../chat/stream/transcript-viewport.tsx";
import { TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT } from "../../../chat/transcript/presentation/transcript-disclosure.tsx";
import { transcriptDisclosureKey } from "../../../chat/transcript/presentation/transcript-disclosure-key.ts";
import { activitySpanEnterFadeKey, useTranscriptEntry } from "../../../chat/transcript/presentation/transcript-entry.ts";
import { revealChicklet } from "../../../chat/transcript/presentation/transcript-reveal.ts";
import type { ActivityGroupItem, ActivityGroupSection } from "../../../chat/transcript/projection/transcript-item-model.ts";
import type { WorkerTranscriptCache } from "../../../chat/worker/worker-transcript.ts";
import type { OpenWorkerOptions } from "../../../chat/worker/workers-model.ts";
import { observeSharedContentBox } from "../../../layout/shared-resize-observer.ts";
import { useNoticesOptional } from "../../../notices/notice-reporter.tsx";
import { scrollportMotionForViewport } from "../../../platform/scrolling/scrollport-motion.ts";
import type { AppStore } from "../../../store/app-state-model.ts";
import { CommandActivitySpan } from "../../tool/CommandActivitySpan.tsx";
import { TranscriptDiffGroup } from "../TranscriptDiffGroup.tsx";
import { ActivityToolEntry } from "../WorkerTranscriptRows.tsx";
import { ActivityGroupApprovals } from "./ActivityGroupApprovals.tsx";

type Props = {
  item: ActivityGroupItem;
  taskMatches: ReadonlyMap<string, WorkerTask>;
  sessionWorkers: WorkerTask[];
  appStore?: AppStore;
  messages: Message[];
  workerTranscripts?: WorkerTranscriptCache;
  onOpenWorker?: (workerId: string, opts?: OpenWorkerOptions) => void;
  sessionId?: string | null;
  projectId?: string;
  rootRefs?: readonly ResolveProjectRoot[];
  branchJobId?: string;
  checkpointClient?: LycaonClient | null;
};

export function ActivityGroupCard(props: Props) {
  const notices = useNoticesOptional();
  const viewport = useTranscriptViewport();
  const sessionActivities = () =>
    props.appStore && props.sessionId
      ? Object.values(sessionActivityFor(props.appStore, props.sessionId).activities ?? {})
      : undefined;
  const { bindTranscriptEntry } = useTranscriptEntry(() => ({
    sessionId: props.sessionId ?? undefined,
    entryKey: activitySpanEnterFadeKey(props.item.key),
  }));

  const [cardEl, setCardEl] = createSignal<HTMLElement>();
  const sectionEls = new Map<ActivityGroupSection, HTMLElement>();
  let prevOffsets = new Map<ActivityGroupSection, number>();

  const reconcileSectionOffsets = () => {
    const root = cardEl();
    if (!root) return;
    const order = props.item.sectionOrder;
    if (order.length <= 1) {
      prevOffsets = new Map();
      return;
    }
    const nextOffsets = new Map<ActivityGroupSection, number>();
    for (const section of order) {
      const el = sectionEls.get(section);
      if (el) nextOffsets.set(section, el.offsetTop);
    }

    const scroller = viewport?.stream();
    if (scroller && viewport && !viewport.following() && prevOffsets.size > 0) {
      const scrollerRect = scroller.getBoundingClientRect();
      const cardRect = root.getBoundingClientRect();
      const lineY = scrollerRect.top + scroller.clientTop;
      const readingOffsetInCard = lineY - cardRect.top;
      if (readingOffsetInCard > 0 && cardRect.bottom > lineY) {
        // The lowest section that starts above the reading line holds the reader.
        for (let idx = order.length - 1; idx >= 1; idx--) {
          const section = order[idx];
          if (!section) continue;
          const before = prevOffsets.get(section);
          const after = nextOffsets.get(section);
          if (before === undefined || after === undefined) continue;
          if (before <= readingOffsetInCard) {
            const delta = after - before;
            if (delta !== 0) {
              const currentOffset = scrollportMotionForViewport(scroller)?.offsetY() ?? scroller.scrollTop;
              viewport.shiftVirtualContent(delta, currentOffset);
            }
            break;
          }
        }
      }
    }
    prevOffsets = nextOffsets;
  };

  createEffect(
    () => ({
      root: cardEl(),
      order: props.item.sectionOrder,
      stream: viewport?.stream(),
    }),
    ({ root, order }) => {
      if (!root) return;
      sectionEls.clear();
      for (const element of root.children) {
        if (!(element instanceof HTMLElement)) continue;
        const section = order.find((name) => element.dataset.activityGroupSection === name);
        if (section) sectionEls.set(section, element);
      }
      let disposed = false;
      let reconcileQueued = false;
      // Microtask coalescing batches bursts from disclosure events and ResizeObserver
      // into one reconcile before paint in the same frame.
      const scheduleReconcile = () => {
        if (disposed || reconcileQueued) return;
        reconcileQueued = true;
        queueMicrotask(() => {
          reconcileQueued = false;
          if (!disposed) untrack(reconcileSectionOffsets, false);
        });
      };
      root.addEventListener(TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT, scheduleReconcile);
      const cleanups = [...sectionEls.values()].map((element) =>
        observeSharedContentBox(element, scheduleReconcile),
      );
      untrack(reconcileSectionOffsets, false);
      return () => {
        disposed = true;
        root.removeEventListener(TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT, scheduleReconcile);
        for (const stop of cleanups) stop();
      };
    },
  );

  const showActivity = (toolCallId: string, path?: string) => {
    const sid = props.sessionId?.trim();
    if (!sid || !toolCallId.trim()) return;
    void revealChicklet(
      () => cardEl()?.closest<HTMLElement>(".den-chat-stream") ?? null,
      {
        sessionId: sid,
        anchor: {
          chicklet: "tool",
          anchorId: toolCallId.trim(),
          path,
          persistExpansion: true,
        },
      },
    );
  };

  return (
    <section
      ref={(el) => {
        setCardEl(el);
        bindTranscriptEntry(el);
      }}
      class="den-activity-group den-transcript-card"
      data-testid="activity-group-card"
      data-sections={props.item.sectionOrder.join(",")}
    >
      <For each={props.item.sectionOrder}>
        {(section) => (
          <div
            class="den-activity-group-section"
            data-activity-group-section={section}
          >
            <Switch>
              <Match when={section === "activities"}>
                <CommandActivitySpan
                  chrome="section"
                  disclosureKey={transcriptDisclosureKey.activityGroupActivities(props.item.key)}
                  label={props.item.headline}
                  entries={props.item.entries}
                  layout="chat"
                  sessionId={props.sessionId ?? undefined}
                  entryKey={props.item.key}
                  messages={props.messages}
                  activities={sessionActivities()}
                  renderToolEntry={(part) => (
                    <ActivityToolEntry
                      part={part()}
                      matchedWorker={props.taskMatches.get(part().id)}
                      sessionWorkers={props.sessionWorkers}
                      appStore={props.appStore}
                      messages={props.messages}
                      workerTranscripts={props.workerTranscripts}
                      onOpenWorker={props.onOpenWorker}
                      layout="chat"
                      sessionId={props.sessionId}
                      projectId={props.projectId}
                      rootRefs={props.rootRefs}
                      client={props.checkpointClient}
                    />
                  )}
                />
              </Match>
              <Match when={section === "approvals"}>
                <ActivityGroupApprovals
                  groupKey={props.item.key}
                  approvals={props.item.approvals}
                  sessionId={props.sessionId}
                  projectId={props.projectId}
                  client={props.checkpointClient}
                  onShowActivity={(toolCallId) => showActivity(toolCallId)}
                  onError={(err) => notices.reportError(err)}
                />
              </Match>
              <Match when={section === "files"}>
                <TranscriptDiffGroup
                  chrome="section"
                  disclosureKey={transcriptDisclosureKey.activityGroupFiles(props.item.key)}
                  folds={props.item.folds}
                  omitted={props.item.filesOmitted}
                  layout="chat"
                  sessionId={props.sessionId}
                  projectId={props.projectId}
                  rootRefs={props.rootRefs}
                  jobId={props.branchJobId}
                  entryKey={props.item.key}
                  onShowActivity={showActivity}
                />
              </Match>
            </Switch>
          </div>
        )}
      </For>
    </section>
  );
}
