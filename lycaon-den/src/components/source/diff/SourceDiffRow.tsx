import { ThemeIcon } from "../../primitives/ThemeIcon.tsx";
import { Scrollport } from "../../primitives/Scrollport.tsx";
import { For, Show, createMemo, createEffect, createSignal, untrack } from "solid-js";
import { useRowAccordion } from "../../../chat/transcript/presentation/row-accordion.ts";
import type { FileEditLineStat } from "../../../chat/file-edit/file-edit-fold.ts";
import { openDiffViewer } from "../../../platform/navigation/in-app-diff.ts";
import { diffCollapsedPref, diffWordWrapPref } from "../../../settings/appearance/display-prefs.ts";
import { SourcePathLink } from "../SourcePathLink.tsx";
import { ShowLatest } from "../../primitives/ShowLatest.tsx";
import { SourceChangeChip } from "./SourceChangeChip.tsx";
import { LineStat, WholeFileDetails } from "./SourceDiffParts.tsx";
import { wholeFileChange } from "../reader/source-reader-change.ts";
import { animateHeightToggle, heightToggleTargetFor } from "../../../ui/height-toggle-motion.ts";
import { createDisclosureSummaryRef } from "../../../ui/disclosure-summary.ts";
import { SOURCE_COMPARISON_FAILURE, SOURCE_SEARCH_FAILURE, SourceReader, type SourceReaderHandle } from "../reader/SourceReader.tsx";
import { observeSurfaceFailure } from "../../../notices/surface-failure.ts";
import { bindReaderFind } from "../reader/source-reader-find.ts";
import { useTranscriptViewport } from "../../../chat/stream/transcript-viewport.tsx";
import { sameDiffRowRevisions, type DiffRowSource } from "./diff-row-source.ts";
import type { TranscriptDisclosureKey } from "../../../chat/transcript/presentation/transcript-disclosure-key.ts";

type Props = {
  source: DiffRowSource;
  onNetStat?: (stat: FileEditLineStat) => void;
  /** Set when the owner measures this row's net change. */
  netStat?: () => FileEditLineStat | undefined;
  chrome?: "card" | "row";
  /** Holds the measured net-diff height until the reader loads. */
  reserve?: number;
  /** Transcript identity of this disclosure. */
  disclosureKey?: TranscriptDisclosureKey;
  onShowActivity?: (target: { toolCallId: string; path: string }) => void;
};

type ActiveRevision = "net" | number;

function DisclosureCaret(props: { open: boolean }) {
  return (
    <span
      class={`den-tool-chicklet-caret den-file-edit-diff-caret${
        props.open ? " den-file-edit-diff-caret--open" : ""
      }`}
      aria-hidden="true"
    />
  );
}

/** One file's change, with its net range and the revisions that composed it. */
export function SourceDiffRow(props: Props) {
  const viewport = useTranscriptViewport();
  const accordion = useRowAccordion();
  // Virtualized rows retain disclosure state across remounts.
  const initialOpen = untrack(() => accordion?.heldOpen?.(props.source.key) ?? null, false);
  const [openOverride, setOpenOverride] = createSignal<boolean | null>(initialOpen);
  const [active, setActive] = createSignal<ActiveRevision>("net");
  const [findRoot, setFindRoot] = createSignal<HTMLElement | null>(null);
  let root: HTMLElement | undefined;
  let header: HTMLElement | undefined;
  let toggle: HTMLButtonElement | undefined;

  const asRow = () => props.chrome === "row";
  // Rows start closed; cards follow the display preference.
  const bodyOpen = () =>
    openOverride() ?? (asRow() ? false : !diffCollapsedPref());

  // A source rebuilt from the same writes leaves the strip and its comparison alone.
  const revisions = createMemo(() => props.source.revisions, { equals: sameDiffRowRevisions });
  const hasRevisions = () => revisions().length > 1;
  const activeIndex = (): number | null => {
    const at = active();
    return at === "net" || !revisions()[at] ? null : at;
  };
  const [hostStat, setHostStat] = createSignal<FileEditLineStat | null>(null);
  const [statError, setStatError] = createSignal<unknown>();
  const [readerHandle, setReaderHandle] = createSignal<SourceReaderHandle>();
  const access = createMemo(() => props.source.access(activeIndex()));
  const ownerNet = () => (activeIndex() == null ? props.netStat?.() : undefined);
  const stat = () => props.source.stat(activeIndex()) ?? ownerNet() ?? hostStat();
  createEffect(
    () => {
      const reader = access();
      const index = activeIndex();
      const revisionCount = revisions().length;
      // An owner that measures the net change leaves it to the owner.
      const ownerMeasures = index == null && props.netStat && revisionCount > 1;
      const shouldRead = Boolean(reader && !ownerMeasures && (revisionCount > 1 || bodyOpen()));
      return { reader, index, shouldRead };
    },
    ({ reader, index, shouldRead }) => {
      setHostStat(null);
      setStatError(undefined);
      if (!reader || !shouldRead) return;
      let cancelled = false;
      void untrack(() => reader.summary(), false).then((summary) => {
        if (cancelled) return;
        setHostStat(summary);
        if (index == null) props.onNetStat?.(summary);
      }).catch((cause) => { if (!cancelled) setStatError(cause); });
      return () => { cancelled = true; };
    },
  );
  const searchState = bindReaderFind({ access, host: findRoot, collapsed: () => !bodyOpen(),
    expand: () => { const previous = openOverride(); setOpenOverride(true); return () => setOpenOverride(previous); },
    reveal: async (row, match) => { setOpenOverride(true); await Promise.resolve(); await readerHandle()?.revealRow(row, match); },
  });

  // A source without a project has no readable access, so nothing to report.
  observeSurfaceFailure(SOURCE_COMPARISON_FAILURE, statError, () => props.source.projectId);
  observeSurfaceFailure(SOURCE_SEARCH_FAILURE, searchState.error, () => props.source.projectId);

  const change = () => props.source.change(activeIndex());
  const path = () => props.source.path(activeIndex());
  const navigationTarget = () => props.source.navigationTarget?.(activeIndex());
  const openable = () => {
    const target = navigationTarget();
    return target === undefined ? props.source.openable(activeIndex()) : target !== null;
  };
  const isNoop = () => props.source.isNoop(activeIndex());
  const wholeFile = () => wholeFileChange(change());

  function openFullscreen() {
    const reader = access(); if (!reader) return;
    setOpenOverride(true);
    const target = navigationTarget();
    openDiffViewer({
      projectId: props.source.projectId,
      path: path(),
      reader,
      change: change(),
      rootId: target?.root_id ?? props.source.rootId(activeIndex()),
      fileId: target?.file_id,
      jobId: target?.worker_id ?? props.source.jobId ?? undefined,
      ...(target?.worktree_id ? { worktreeId: target.worktree_id } : {}),
    });
  }

  const inlineWrap = () => diffWordWrapPref();
  const [readerReady, setReaderReady] = createSignal(false);
  // Reserved height applies only to the net diff.
  const reserved = () =>
    props.reserve && !readerReady() && activeIndex() === null && !isNoop() ? `${props.reserve}px` : undefined;

  // Find reveals are instant; user toggles animate.
  function applyOpen(next: boolean): void {
    const currentTarget = (root ? heightToggleTargetFor(root) : undefined) ?? bodyOpen();
    if (next === currentTarget) return;
    const direction = next ? "open" : "close";
    const finishMotion = viewport?.beginDisclosureMotion(props.disclosureKey, direction);
    if (!root) {
      setOpenOverride(next);
      finishMotion?.();
      return;
    }
    animateHeightToggle(root, {
      direction,
      showBody: () => setOpenOverride(true),
      // Conditional unmounting needs no display hold.
      hideBody: () => {},
      closeBody: () => setOpenOverride(false),
      resetBodyVisibility: () => {},
      collapsedHeight: () => header?.getBoundingClientRect().height ?? 0,
      bodyStillOpen: () => bodyOpen(),
      onSettled: finishMotion,
    });
  }

  if (accordion) {
    createEffect(
      () => props.source.key,
      (key) => accordion.register({
        key,
        el: () => root ?? null,
        domOpen: () => bodyOpen(),
        apply: applyOpen,
      }),
    );
    if (accordion.recordOpen) {
      const record = accordion.recordOpen;
      // Only this row's own state is recorded; the record's reads are not dependencies.
      createEffect(
        () => ({ key: props.source.key, open: bodyOpen() }),
        ({ key, open }) => untrack(() => { record(key, open); }, false),
      );
    }
  }

  function toggleDiff() {
    if (accordion) {
      accordion.toggle(props.source.key);
      return;
    }
    const currentTarget = (root ? heightToggleTargetFor(root) : undefined) ?? bodyOpen();
    applyOpen(!currentTarget);
  }

  const bindSummary = createDisclosureSummaryRef(() => toggle);
  return (
    <article
      ref={(el) => {
        root = el;
        setFindRoot(el);
      }}
      class={["den-file-edit-diff", { "den-transcript-card": !asRow(), "den-transcript-disclosure-card": !asRow() }]}
      data-testid="file-edit-diff"
      data-path={path()}
      data-chrome={asRow() ? "row" : "card"}
      data-expanded={bodyOpen() ? "true" : "false"}
      data-disclosure-key={props.disclosureKey}
    >
      <div
        ref={(el) => {
          header = el;
          bindSummary(el);
        }}
        class="den-file-edit-diff-header"
      >
        <SourcePathLink
          truncate
          strong
          path={path()}
          rootId={props.source.rootId(activeIndex())}
          openable={false}
          navigationTarget={navigationTarget() ?? undefined}
          change={wholeFileChange(change())}
          projectId={props.source.projectId}
          jobId={props.source.jobId}
          rootRefs={props.source.rootRefs}
          chatDestination={props.source.chatDestination}
        />
        <span class="den-file-edit-diff-fill" aria-hidden="true" />
        <SourceChangeChip change={change()} />
        <Show
          when={!isNoop()}
          fallback={
            <span
              class="den-file-edit-diff-stat den-file-edit-diff-stat--noop"
              data-testid="file-edit-diff-stat"
            >
              no net change
            </span>
          }
        >
          <Show keyed when={stat()} fallback={<Show when={!statError()}><span role="status">Comparing…</span></Show>}>{value => <LineStat stat={value} />}</Show>
        </Show>
        <Show when={hasRevisions()}>
          <span
            class="den-file-edit-diff-writes"
            data-testid="file-edit-diff-writes"
          >
            {revisions().length} edits
          </span>
        </Show>
        <button
          ref={(el) => { toggle = el; }}
          type="button"
          class="den-file-edit-diff-disclosure"
          aria-expanded={bodyOpen() ? "true" : "false"}
          aria-label={`${bodyOpen() ? "Collapse" : "Show"} diff for ${path()}`}
          data-testid="file-edit-diff-toggle"
          onClick={toggleDiff}
        >
          <Show when={asRow()} fallback={<DisclosureCaret open={bodyOpen()} />}>
            <span class="den-row-mark" aria-hidden="true" />
          </Show>
        </button>
      </div>

      <Show when={searchState.pending()}><span role="status">Finding in file…</span></Show>
      <Show when={bodyOpen()}>
        <div class="den-file-edit-diff-body">
          <Show when={hasRevisions()}>
            <Scrollport
              class="den-file-edit-diff-strip"
              contentClass="den-file-edit-diff-strip__content"
              axis="x"
              role="group"
              aria-label={props.source.revisionsLabel}
              data-testid="file-edit-diff-strip"
            >
              <button
                type="button"
                class="den-file-edit-diff-step"
                aria-pressed={activeIndex() === null ? "true" : "false"}
                data-testid="file-edit-diff-net"
                onClick={() => setActive("net")}
              >
                {props.source.netLabel}
              </button>
              <span class="den-file-edit-diff-step-sep" aria-hidden="true" />
              <For each={revisions()}>
                {(revision, index) => (
                  <button
                    type="button"
                    class="den-file-edit-diff-step"
                    aria-pressed={activeIndex() === index() ? "true" : "false"}
                    aria-label={revision.ariaLabel}
                    data-testid={`file-edit-diff-step-${index() + 1}`}
                    onClick={() => setActive(index())}
                  >
                    {revision.label}
                  </button>
                )}
              </For>
            </Scrollport>
          </Show>
          <div
            class="den-file-edit-diff-viewport"
            style={{ "min-height": reserved() }}
          >
            <Show
              when={!isNoop()}
              fallback={
                <p class="den-file-edit-diff-noop">{props.source.noopNote}</p>
              }
            >
              <Show
                when={wholeFile()}
                keyed
                fallback={
                  // Reader reuse keeps the current comparison visible during loading.
                  <ShowLatest when={access()} fallback={<p>Reconnect to read this comparison.</p>}>{reader =>
                    <SourceReader projectId={props.source.projectId} access={reader()} path={path()} wrap={inlineWrap()} onHandle={setReaderHandle} onReady={setReaderReady} find={false} scrollPastEnd={false} />
                  }</ShowLatest>
                }
              >
                {(whole) => <WholeFileDetails change={whole} path={path()} stat={stat()} onView={openFullscreen} />}
              </Show>
            </Show>
          </div>

          <footer class="den-file-edit-diff-footer">
            <div class="den-file-edit-diff-footer-links">
              <Show when={openable() !== false}>
                <SourcePathLink
                  label="Open in Files"
                  path={path()}
                  rootId={props.source.rootId(activeIndex())}
                  navigationTarget={navigationTarget() ?? undefined}
                  projectId={props.source.projectId}
                  jobId={props.source.jobId}
                  rootRefs={props.source.rootRefs}
                  chatDestination={props.source.chatDestination}
                />
              </Show>
              <Show when={props.onShowActivity && props.source.activityTarget?.(activeIndex())} keyed>
                {(target) => (
                  <button
                    type="button"
                    class="den-show-activity-button"
                    data-testid="file-edit-show-activity"
                    onClick={() => props.onShowActivity?.(target)}
                  >
                    Show activity
                  </button>
                )}
              </Show>
            </div>
            <button
              type="button"
              class="den-file-edit-diff-fullscreen-btn den-inset-icon-btn"
              aria-label="Full screen"
              onClick={openFullscreen}
            >
              <ThemeIcon slot="expand" size={14} />
            </button>
          </footer>
        </div>
      </Show>
    </article>
  );
}
