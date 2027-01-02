import { Show, createEffect, createMemo, createSignal, onCleanup, untrack, type Accessor } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { ResolveProjectRoot } from "../../api/project-path.ts";
import type { Message } from "../../api/types.ts";
import { commitStreamScroll } from "../../chat/stream/stream-scroll.ts";
import {
  registerTranscriptViewport,
  useTranscriptViewport,
} from "../../chat/stream/transcript-viewport.tsx";
import { TOOL_CONTENT_REVEAL_EVENT } from "../../chat/tool/tool-part-find.ts";
import { findController } from "../../find/find-controller.ts";
import type { VirtualListMatch } from "../../find/virtual-list-find.ts";
import type { TranscriptSeam } from "../../chat/transcript/layout/transcript-spacing.ts";
import {
  createTranscriptDisclosureStore,
  TranscriptDisclosureProvider,
} from "../../chat/transcript/presentation/disclosure-state.tsx";
import type { reviewTurnsByAssistant } from "../../chat/transcript/presentation/review-turns.ts";
import type { TranscriptRevealAnchor } from "../../chat/transcript/presentation/transcript-reveal-target.ts";
import type { DisplayTranscriptItem } from "../../chat/transcript/projection/transcript-item-model.ts";
import { ArtifactDedupProvider } from "../../chat/visual/artifact-dedup-context.tsx";
import type { CanonicalArtifactPlacements } from "../../chat/visual/visual-artifact-canonical.ts";
import {
  searchWorkerItem,
  workerItemHasExternalFind,
} from "../../chat/worker/worker-item-find.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import type { CitationExploreContext } from "../citation/CitationGroundingPanel.tsx";
import { VirtualCardList } from "../primitives/VirtualCardList.tsx";
import { TranscriptItemRow } from "./TranscriptItemRow.tsx";
import type { MessageRecoveryHandlers } from "./UserBubble.tsx";
import type { WorkerRoundJoin } from "../../chat/worker/worker-round-join.ts";

export type WorkerTranscriptListProps = {
  items: DisplayTranscriptItem[];
  artifactPlacements: Accessor<CanonicalArtifactPlacements>;
  workerListRef?: (element: HTMLElement | undefined) => void;
  sessionId?: string | null;
  branchJobId?: string;
  seamForItem: (key: string) => TranscriptSeam | undefined;
  messages: Message[];
  messageById: Accessor<Map<string, Message>>;
  reviewTurns: Accessor<ReturnType<typeof reviewTurnsByAssistant>>;
  checkpointClient?: LycaonClient | null;
  checkpointAppStore?: AppStore;
  projectId?: string;
  rootRefs?: readonly ResolveProjectRoot[];
  /** Session's active root; bare paths in these rows resolve against it. */
  activeRootId?: string;
  projectDir?: string;
  exploreContext: CitationExploreContext;
  onExploreInSearch?: (query: string) => void;
  activePendingPhaseId?: string | null;
  visibleTurnActive: boolean;
  recovery?: MessageRecoveryHandlers;
  workerRounds?: WorkerRoundJoin;
  ensureAnchorLoaded?: (anchor: TranscriptRevealAnchor) => Promise<void>;
};

export function WorkerTranscriptList(props: WorkerTranscriptListProps) {
  // Disclosure state belongs to the worker's child session (its transcript key), so a
  // round's job or a refreshed row keeps it; another session gets its own.
  const workerSession = createMemo(
    () => ({ id: props.sessionId?.trim() ?? "" }),
    { equals: (a, b) => a.id === b.id },
  );

  return (
    <Show when={workerSession()} keyed>
      {(_session) => <WorkerTranscriptListScope {...props} />}
    </Show>
  );
}

function WorkerTranscriptListScope(props: WorkerTranscriptListProps) {
  const viewport = useTranscriptViewport();
  const disclosures = viewport?.disclosures ?? createTranscriptDisclosureStore();
  const [revealKey, setRevealKey] = createSignal<((key: string) => void) | undefined>();
  const [pendingFindReveal, setPendingFindReveal] = createSignal<{
    key: string;
    kind: DisplayTranscriptItem["kind"];
    match: VirtualListMatch;
  } | null>(null);
  createEffect(
    () => [findController.isOpen(), findController.query()] as const,
    () => {
      setPendingFindReveal(null);
    },
  );
  const dispatchFindReveal = (
    key: string,
    kind: DisplayTranscriptItem["kind"],
    match: VirtualListMatch,
  ): boolean => {
    if (!match.toolCallId) return true;
    const row = document.querySelector<HTMLElement>(
      `[data-worker-item-key="${CSS.escape(key)}"]`,
    );
    const tool =
      kind === "activity_group"
        ? row?.querySelector<HTMLElement>(".den-activity-span")
        : row?.querySelector<HTMLElement>(
            `[data-tool-call-id="${CSS.escape(match.toolCallId)}"]`,
          );
    if (!tool) return false;
    tool.dispatchEvent(
      new CustomEvent(TOOL_CONTENT_REVEAL_EVENT, { detail: match }),
    );
    return true;
  };
  createEffect(
    () => props.sessionId?.trim() ?? "",
    () => {
      if (!viewport) return;
      const detachView = untrack(
        () =>
          viewport.attachVirtualWindow({
            measureOrigin: () => {},
            items: () => props.items,
            readingPosition: () => null,
            offsetForPosition: () => null,
            scrollToIndex: (index) => {
              const item = props.items[index];
              if (item) revealKey()?.(item.key);
            },
            scrollToOffset: (offset, opts) => {
              const target = viewport.stream();
              if (target) commitStreamScroll(target, offset, "reveal", { glide: opts.glide });
            },
            ensureAnchorLoaded: async (anchor) => {
              await props.ensureAnchorLoaded?.(anchor);
            },
            ensureRowLoaded: async () => {},
            readingDay: () => null,
          }),
        false,
      );
      const unregister = untrack(() => registerTranscriptViewport(viewport), false);
      return () => {
        unregister();
        detachView();
      };
    },
  );
  onCleanup(() => props.workerListRef?.(undefined));
  return (
    <TranscriptDisclosureProvider value={disclosures}>
      <ArtifactDedupProvider placements={props.artifactPlacements}>
        <div
          role="list"
          class="den-worker-transcript"
          data-testid="message-stream"
          ref={(element) => props.workerListRef?.(element)}
        >
          <VirtualCardList
            items={props.items}
            keyOf={(item) => item.key}
            label="Worker activity"
            estimateSize={120}
            scroll="ancestor"
            keepReadingPosition
            onReveal={(reveal) => setRevealKey(() => reveal)}
            externalFind={workerItemHasExternalFind}
            search={(item, query, sensitive, signal) =>
              searchWorkerItem(
                item,
                props.sessionId ?? undefined,
                query,
                sensitive,
                signal,
              )
            }
            onFindReveal={(item, match) => {
              if (!match.toolCallId) return;
              if (dispatchFindReveal(item.key, item.kind, match)) {
                setPendingFindReveal(null);
              } else {
                setPendingFindReveal({ key: item.key, kind: item.kind, match });
              }
            }}
          >
            {(item) => (
              <div
                role="listitem"
                class="den-seam"
                data-worker-item-key={item().key}
                data-seam={props.seamForItem(item().key)}
                ref={() => {
                  const key = item().key;
                  if (pendingFindReveal()?.key !== key) return;
                  queueMicrotask(() => {
                    const pending = pendingFindReveal();
                    if (
                      pending &&
                      pending.key === key &&
                      dispatchFindReveal(pending.key, pending.kind, pending.match)
                    ) {
                      setPendingFindReveal(null);
                    }
                  });
                }}
              >
                <TranscriptItemRow {...props} item={item} />
              </div>
            )}
          </VirtualCardList>
        </div>
      </ArtifactDedupProvider>
    </TranscriptDisclosureProvider>
  );
}
