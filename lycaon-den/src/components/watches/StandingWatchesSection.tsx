import { For, Show } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { StandingWatch } from "../../api/types.ts";
import {
  formatActivitySpendHeader,
  formatStandingStateLabel,
  formatWatchConditionsSummary,
} from "../../watches/watch-format.ts";
import { formatRunInTimeZone } from "../../watches/watch-schedule-preview.ts";
import {
  deleteProjectStandingWatchAction,
  pauseProjectStandingWatchAction,
  resumeProjectStandingWatchAction,
  runProjectStandingWatchNowAction,
} from "../../watches/watches-actions.ts";
import { BrowseOverflowMenu } from "../browse/BrowseOverflowMenu.tsx";
import type { ContextMenuItem } from "../ContextMenu.tsx";
import type { ActivityActions } from "./activity-actions.ts";
import { ThemeIcon } from "../primitives/ThemeIcon.tsx";
import { DenButton } from "../primitives/DenButton.tsx";
import { StandingWatchRunHistory } from "./StandingWatchRunHistory.tsx";

type Props = {
  projectId: string;
  actions: ActivityActions;
  narrow: boolean;
  hasUnpriced: boolean;
  onDeleted: (id: string, index: number) => void;
  standingWatches: readonly StandingWatch[];
  selectedWatchId: string | null;
  client: () => LycaonClient | null;
  isDisconnected: boolean;
  onSelectWatch: (watchId: string | null) => void;
  onEdit: (watchId: string, trigger: HTMLElement | null) => void;
  onOpenSession: (sessionId: string) => void;
};

export function StandingWatchesSection(props: Props) {
  const spend = () => formatActivitySpendHeader(props.standingWatches, props.hasUnpriced);
  const disabledFor = (id: string) => props.isDisconnected || props.actions.busy(id);
  const menuItemsFor = (w: StandingWatch, opener: () => HTMLElement | null): ContextMenuItem[] => {
    const disabled = disabledFor(w.watch_id);
    const items: ContextMenuItem[] = [];
    if (w.state === "enabled" || w.state === "paused") {
      items.push({
        label: "Run now",
        disabled,
        testId: `standing-watch-run-now-${w.watch_id}`,
        onSelect: () =>
          void props.actions.run(w.watch_id, (c) =>
            runProjectStandingWatchNowAction(c, props.projectId, w.watch_id, w.revision),
          ),
      });
    }
    if (w.state === "enabled") {
      items.push({
        label: "Pause",
        disabled,
        testId: `standing-watch-pause-${w.watch_id}`,
        onSelect: () =>
          void props.actions.run(w.watch_id, (c) =>
            pauseProjectStandingWatchAction(
              c,
              props.projectId,
              w.watch_id,
              w.revision,
            ),
          ),
      });
    } else if (w.state === "paused") {
      items.push({
        label: "Resume",
        disabled,
        testId: `standing-watch-resume-${w.watch_id}`,
        onSelect: () =>
          void props.actions.run(w.watch_id, (c) =>
            resumeProjectStandingWatchAction(
              c,
              props.projectId,
              w.watch_id,
              w.revision,
            ),
          ),
      });
    }

    if (props.narrow) items.push({
      label: "Edit",
      disabled,
      testId: `standing-watch-edit-${w.watch_id}`,
      onSelect: () => props.onEdit(w.watch_id, opener()),
    });

    items.push({
      label: "Delete",
      danger: true,
      disabled,
      testId: `standing-watch-delete-${w.watch_id}`,
      onSelect: () =>
        void props.actions.run(w.watch_id, async (c) => {
          const index = props.standingWatches.findIndex(item => item.watch_id === w.watch_id);
          await deleteProjectStandingWatchAction(c, props.projectId, w.watch_id, w.revision);
          props.onDeleted(w.watch_id, index);
        }),
    });

    return items;
  };

  return (
    <Show when={props.standingWatches.length > 0}>
      <section
        class="flex flex-col gap-den-3"
        aria-label="Standing watches"
        data-testid="activity-standing-watches-section"
      >
        <h2 class="text-den-body font-medium text-den-text-primary">
          Standing watches
        </h2>

        <Show when={spend()}>
          <p class="den-stage-activity-hint" data-testid="activity-daily-spend-line">{spend()}</p>
        </Show>
        <ul class="den-stage-activity-rows" data-testid="standing-watches-list">
          <For each={props.standingWatches} keyed={watch => watch.watch_id}>
            {watch => {
              let actions!: HTMLDivElement;
              const opener = () => actions.querySelector<HTMLElement>('[aria-haspopup="menu"]');
              const id = () => watch().watch_id;
              const selected = () => props.selectedWatchId === id();
              const next = () => {
                const w = watch();
                const ms = Date.parse(w.next_run_at ?? "");
                if (w.state === "enabled" && Number.isFinite(ms)) return "Next run " + formatRunInTimeZone(ms, w.time_zone);
                return formatStandingStateLabel(w.state, w.state_reason);
              };
              const reset = () => {
                const ms = Date.parse(watch().daily_reset_at ?? "");
                return Number.isFinite(ms) ? formatRunInTimeZone(ms, watch().time_zone) : undefined;
              };
              return (
                <li class="den-stage-activity-row" data-activity-row={`watch:${id()}`} data-testid={`standing-watch-row-${id()}`}>
                  <div class="den-stage-activity-row-main">
                    <button type="button" class="den-stage-activity-disclosure" aria-expanded={selected() ? "true" : "false"}
                      data-testid={`standing-watch-select-${id()}`} data-activity-action="history"
                      onClick={() => props.onSelectWatch(selected() ? null : id())}>
                      <span class="flex items-center gap-den-1 text-den-body font-medium text-den-text-primary" data-testid={`standing-watch-name-${id()}`}>
                        <ThemeIcon slot="chevron-down" size={12} class={selected() ? "shrink-0" : "shrink-0 -rotate-90"} />
                        <span class="min-w-0">{watch().name}</span>
                      </span>
                      <span class="den-stage-activity-hint" data-testid={`standing-watch-summary-${id()}`}>
                        {formatWatchConditionsSummary(watch().conditions, { timeZone: watch().time_zone, repeat: true })}
                      </span>
                      <span class="den-stage-activity-hint" data-testid={`standing-watch-state-${id()}`}>{next()}</span>
                    </button>
                    <div ref={actions} class="den-stage-activity-row-actions">
                      <Show when={!props.narrow}>
                        <DenButton compact variant="ghost" disabled={disabledFor(id())}
                          data-activity-action="edit" data-testid={`standing-watch-edit-${id()}`}
                          onClick={event => props.onEdit(id(), event.currentTarget)}>Edit</DenButton>
                      </Show>
                      <BrowseOverflowMenu testId={`standing-watch-menu-${id()}`} label={`Actions for ${watch().name}`}
                        variant="icon" disabled={disabledFor(id())} items={menuItemsFor(watch(), opener)} />
                    </div>
                  </div>
                  <Show when={props.actions.error(id())}>
                    {message => <p role="alert" class="text-den-caption text-den-err" data-testid={`standing-watch-row-error-${id()}`}>{message()}</p>}
                  </Show>
                  <Show when={selected()}>
                    <div class="flex flex-col gap-den-2" data-testid={`standing-watch-detail-${id()}`}>
                      <p class="den-stage-activity-hint">
                        Owner · {watch().owner_person_id}
                        <Show when={watch().last_outcome}> · Last outcome · {watch().last_outcome}</Show>
                      </p>
                      <Show when={reset()}>{stamp => <p class="den-stage-activity-hint">Daily budget resets {stamp()}</p>}</Show>
                      <StandingWatchRunHistory projectId={props.projectId} watch={watch()} client={props.client}
                        onOpenSession={props.onOpenSession} />
                    </div>
                  </Show>
                </li>
              );
            }}
          </For>
        </ul>
      </section>
    </Show>
  );
}
