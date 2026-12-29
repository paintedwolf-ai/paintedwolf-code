import { For, Show, createEffect, createSignal, onCleanup, untrack } from "solid-js";
import type { CoordinatorBatchPhase, ProgressStep } from "../api/types.ts";
import { BATCH_PHASE_LABELS } from "../chat/progress/batch-phase-copy.generated.ts";
import { turnClockElapsedMs } from "../chat/session/turn-clock.ts";
import { useNow } from "../time/now.ts";
import { formatDuration } from "../time/time-copy.ts";
import {
  isTerminalProgressStep,
  visibleBatchPhase,
} from "../chat/progress/progress-model.ts";
import { ContextRing } from "./chatview/ContextRing.tsx";
import { ProgressStepRow } from "./ProgressStepRow.tsx";
import { Scrollport } from "./primitives/Scrollport.tsx";
import { chromeProps } from "../styling/ui-chrome.ts";

export type ProgressStripProps = {
  batchPhase?: CoordinatorBatchPhase;
  steps?: readonly ProgressStep[];
  onOpenWorklog?: () => void;
  worklogOpen?: boolean;
  /** Banked model time in milliseconds. */
  activeMs?: number;
  running?: boolean;
  /** RFC 3339 clock-resume instant. */
  runningSince?: string;
  /** Current prompt-token count. */
  contextPrompt?: number;
  /** Model context-window size. */
  contextWindow?: number;
  /** Prompt-token compaction threshold. */
  compactionThreshold?: number;
  embedded?: boolean;
  /** Whether the transcript contains the completion row. */
  archivedInTranscript?: boolean;
};

type DisplayRow = ProgressStep & { leaving: boolean; key: string };

function keyedSteps(items: readonly ProgressStep[]): Array<{ step: ProgressStep; key: string }> {
  const seen = new Map<string, number>();
  return items.map((step) => {
    const count = seen.get(step.label) ?? 0;
    seen.set(step.label, count + 1);
    return { step, key: `${step.label}\0${count}` };
  });
}

function sameVerification(
  previous: ProgressStep["verification"],
  next: ProgressStep["verification"],
): boolean {
  return previous === next || (
    previous?.status === next?.status &&
    previous?.subject === next?.subject &&
    previous?.version === next?.version &&
    previous?.receipt_id === next?.receipt_id &&
    previous?.reason === next?.reason &&
    previous?.assertion === next?.assertion
  );
}

function splitProgressColumns<T>(items: readonly T[]): [T[], T[]] {
  if (items.length === 0) return [[], []];
  const mid = Math.ceil(items.length / 2);
  return [items.slice(0, mid), items.slice(mid)];
}

/** The live coordinator phase and checklist. */
export function ProgressStrip(props: ProgressStripProps) {
  const [collapsed, setCollapsed] = createSignal(false);
  const [bodyPull, setBodyPull] = createSignal(false);

  const nowMs = useNow("second", () => props.running === true);
  const elapsedMs = () =>
    turnClockElapsedMs(
      {
        active_ms: props.activeMs ?? 0,
        running: props.running === true,
        running_at: props.runningSince,
      },
      nowMs(),
    );
  const showElapsed = () => props.running || elapsedMs() > 0;

  const steps = () => props.steps ?? [];
  const phaseChip = () => visibleBatchPhase(props.batchPhase);

  const ITEM_EXIT_MS = 240;
  const [rows, setRows] = createSignal<DisplayRow[]>(
    keyedSteps(untrack(steps)).map(({ step, key }) => ({ ...step, key, leaving: false })),
  );
  const exitTimers = new Map<string, ReturnType<typeof setTimeout>>();
  const itemCount = () =>
    steps().filter((s) => !isTerminalProgressStep(s.state)).length;
  createEffect(() => ({
    incoming: steps(),
    embedded: props.embedded === true,
    // Keep terminal rows until transcript archival.
    retainTerminalRows: props.archivedInTranscript !== true,
  }), ({ incoming, embedded, retainTerminalRows }) => {
    const nextItems = keyedSteps(incoming);
    const incomingByKey = new Map(nextItems.map(({ step, key }) => [key, step]));
    setRows((prev) => {
      const prevByKey = new Map(prev.map((row) => [row.key, row]));
      const result: DisplayRow[] = [];
      const activeKeys = new Set<string>();
      for (const { step, key } of nextItems) {
        if (!retainTerminalRows && isTerminalProgressStep(step.state)) continue;
        activeKeys.add(key);
        const t = exitTimers.get(key);
        if (t) {
          clearTimeout(t);
          exitTimers.delete(key);
        }
        const existing = prevByKey.get(key);
        if (
          existing &&
          !existing.leaving &&
          existing.state === step.state &&
          sameVerification(existing.verification, step.verification)
        ) {
          result.push(existing);
        } else {
          result.push({ ...step, key, leaving: false });
        }
      }
      for (const [index, row] of prev.entries()) {
        if (activeKeys.has(row.key)) continue;
        if (embedded) {
          const t = exitTimers.get(row.key);
          if (t) {
            clearTimeout(t);
            exitTimers.delete(row.key);
          }
        } else {
          const departing = incomingByKey.get(row.key) ?? row;
          if (!exitTimers.has(row.key)) {
            exitTimers.set(
              row.key,
              setTimeout(() => {
                exitTimers.delete(row.key);
                setRows((cur) => cur.filter((r) => r.key !== row.key));
              }, ITEM_EXIT_MS),
            );
          }
          result.splice(Math.min(index, result.length), 0, {
            ...departing,
            key: row.key,
            leaving: true,
          });
        }
      }
      return result;
    });
  });
  onCleanup(() => {
    for (const t of exitTimers.values()) clearTimeout(t);
  });

  const showStrip = () =>
    props.embedded || phaseChip() != null || rows().length > 0;
  const bodyOpen = () => (props.embedded ? true : !collapsed());
  const embeddedColumns = () => splitProgressColumns(rows());

  let listScrollEl: HTMLDivElement | undefined;
  let columnsScrollEl: HTMLDivElement | undefined;
  createEffect(bodyOpen, (open, wasOpen) => {
    if (!open || wasOpen) return;
    const frame = requestAnimationFrame(() => {
      const scrollEl = columnsScrollEl ?? listScrollEl;
      if (scrollEl) scrollEl.scrollTop = scrollEl.scrollHeight;
    });
    return () => cancelAnimationFrame(frame);
  }, { schedule: true });

  return (
    <Show when={showStrip()}>
      <section
        class={["progress-strip", {
          "progress-strip--collapsed": collapsed(),
          "progress-strip--embedded": props.embedded === true,
        }]}
        data-testid="progress-strip"
      >
        <header class="progress-strip__header" {...chromeProps()}>
          <Show when={props.onOpenWorklog}>
            <button
              type="button"
              class="den-inline-control"
              data-tone="accent"
              data-testid="worklog-open"
              aria-haspopup="dialog"
              aria-expanded={props.worklogOpen === true ? "true" : "false"}
              aria-label="Open worklog"
              onClick={() => props.onOpenWorklog?.()}
            >
              Worklog
            </button>
          </Show>
          <Show when={phaseChip()}>
            {(phase) => (
              <span
                class="den-status-mark"
                data-testid="progress-batch-phase"
                data-phase={phase()}
                data-tone="accent"
              >
                {BATCH_PHASE_LABELS[phase()]}
              </span>
            )}
          </Show>
          <Show when={!props.embedded}>
            <button
              type="button"
              class="progress-strip__toggle"
              aria-expanded={!collapsed() ? "true" : "false"}
              aria-label={collapsed() ? "Expand progress" : "Collapse progress"}
              data-testid="progress-strip-toggle"
              onClick={() => {
                setCollapsed((c) => {
                  if (c) setBodyPull(true);
                  return !c;
                });
              }}
            >
              <span
                class="progress-strip__caret den-tool-chicklet-caret"
                aria-hidden="true"
              />
              <span class="progress-strip__title">Progress</span>
              <span
                class="progress-strip__count"
                data-testid="progress-strip-count"
              >
                {itemCount()}
              </span>
            </button>
          </Show>
          <Show when={showElapsed()}>
            <span
              class="progress-strip__elapsed"
              data-testid="progress-strip-elapsed"
            >
              {formatDuration(elapsedMs())}
            </span>
          </Show>
          <ContextRing
            prompt={props.contextPrompt}
            window={props.contextWindow}
            compactionThreshold={props.compactionThreshold}
            testId="progress-context-meter"
          />
        </header>
        <Show when={props.embedded ? true : bodyOpen() && rows().length > 0}>
          <div
            class={["progress-strip__body", { "progress-strip__body--pull": bodyPull() }]}
            onAnimationEnd={(event) => {
              if (event.animationName === "progress-strip-pull") {
                setBodyPull(false);
              }
            }}
          >
            <Show
              when={rows().length > 0}
              fallback={
                <Show when={props.embedded}>
                  <p class="progress-strip__empty" role="status">
                    No active plan yet.
                  </p>
                </Show>
              }
            >
              <Show
                when={props.embedded}
                fallback={
                  <Scrollport
                    class="progress-strip__list-scroll"
                    contentAs="ul"
                    contentClass="progress-strip__list"
                    viewportRef={(el) => { listScrollEl = el; }}
                  >
                    <For each={rows()}>
                      {(item) => <ProgressStepRow step={item} leaving={item.leaving} />}
                    </For>
                  </Scrollport>
                }
              >
                <Scrollport
                  class="progress-strip__columns"
                  contentClass="progress-strip__columns-content"
                  viewportRef={(el) => { columnsScrollEl = el; }}
                  data-testid="progress-strip-columns"
                >
                  <ul class="progress-strip__column">
                    <For each={embeddedColumns()[0]}>
                      {(item) => <ProgressStepRow step={item} />}
                    </For>
                  </ul>
                  <ul class="progress-strip__column">
                    <For each={embeddedColumns()[1]}>
                      {(item) => <ProgressStepRow step={item} />}
                    </For>
                  </ul>
                </Scrollport>
              </Show>
            </Show>
          </div>
        </Show>
      </section>
    </Show>
  );
}
