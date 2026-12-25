import { For, Show, untrack } from "solid-js";
import type { WatchGate } from "../../api/types.ts";
import { WATCH_CONDITION_KIND, WATCH_GATE_KIND } from "../../api/vocab.generated.ts";
import { EVERY_MINUTES, MAX_CONDITIONS, type ConditionDraft } from "../../watches/watch-conditions.ts";
import { DAY_LABELS, WEEKDAYS, isValidTimeZone, type Day } from "../../watches/watch-format.ts";
import { formatLocalDateTimeInput, resolveWatchInstant } from "../../watches/watch-instant.ts";
import { ShowLatest } from "../primitives/ShowLatest.tsx";
import { ThemeIcon } from "../primitives/ThemeIcon.tsx";
import { DenButton } from "../primitives/DenButton.tsx";
import { DenCheckbox } from "../primitives/DenCheckbox.tsx";
import { DenField } from "../primitives/DenField.tsx";
import { DenInput } from "../primitives/DenInput.tsx";
import { DenNumberInput } from "../primitives/DenNumberInput.tsx";
import { DenSelect } from "../primitives/DenSelect.tsx";
import { WatchSelectorFields, type WatchFields } from "./WatchSelectorFields.tsx";

const kinds = [
  { value: WATCH_CONDITION_KIND.TIMER, label: "Timer" },
  { value: WATCH_CONDITION_KIND.GIT_REF, label: "Git ref" },
  { value: WATCH_CONDITION_KIND.FILE_CHANGE, label: "File change" },
];
const modes = [
  { value: "every_minutes", label: "Interval" },
  { value: "calendar", label: "Calendar" },
  { value: "at", label: "One-time date" },
];
const presets = [
  { value: "every_day", label: DAY_LABELS.every_day },
  { value: "weekdays", label: DAY_LABELS.weekdays },
  { value: "custom", label: "Choose days" },
];

type Props = {
  fields: WatchFields;
  conditions: readonly ConditionDraft[];
  zone: string;
  highlighted?: boolean;
  onChange: (next: ConditionDraft[]) => void;
};

function localInput(at: string, zone: string) {
  if (!at || at.length <= 16 || !isValidTimeZone(zone)) return at;
  const ms = resolveWatchInstant(at, zone);
  return ms === undefined ? at : formatLocalDateTimeInput(ms, zone);
}

export function StandingWatchConditionFields(props: Props) {
  let nextId = untrack(() => 1 + Math.max(-1, ...props.conditions.map(row => row.id)));
  const multiple = () => props.conditions.length > 1;
  const focus = (id: number) => queueMicrotask(() =>
    document.getElementById(props.fields.id("condition-" + id + "-kind"))?.focus());
  const add = () => {
    if (props.conditions.length >= MAX_CONDITIONS) return;
    const id = nextId++;
    props.onChange([...props.conditions, { id, kind: WATCH_CONDITION_KIND.TIMER, every_minutes: "" }]);
    focus(id);
  };
  const remove = (id: number, index: number) => {
    if (!multiple()) return;
    const next = props.conditions.filter(row => row.id !== id);
    props.onChange(next);
    const neighbor = next[index] ?? next.at(-1);
    if (neighbor) focus(neighbor.id);
  };
  return (
    <fieldset class="den-stage-activity-group" data-testid="standing-watch-conditions-fieldset">
      <legend class="den-stage-activity-heading">
        <span>Conditions{props.highlighted ? " (changed)" : ""}</span>
        <DenButton type="button" variant="link" compact class="inline-flex items-center gap-den-1" id={props.fields.id("conditions")}
          data-testid="standing-watch-add-condition" disabled={props.conditions.length >= MAX_CONDITIONS}
          onClick={add}><ThemeIcon slot="plus" size={14} />Add condition</DenButton>
      </legend>
      <Show when={multiple()}><p class="den-stage-activity-hint">Any condition can trigger a run.</p></Show>
      <For each={props.conditions.map(row => row.id)}>
        {(id, index) => (
          <ShowLatest when={props.conditions.find(item => item.id === id)}>
            {row => {
              const update = (next: ConditionDraft) =>
                props.onChange(props.conditions.map(item => item.id === id ? next : item));
              const prefix = "condition-" + id;
              const field = (name: string) => props.fields.id(prefix + "-" + name);
              const description = (name: string) => props.fields.describedBy(prefix + "-" + name);
              const label = () => "Condition " + (index() + 1);
              const mode = () => row().calendar ? "calendar" : row().at !== undefined ? "at" : "every_minutes";
              const switchKind = (kind: string) => {
                if (kind === row().kind) return;
                if (kind === WATCH_CONDITION_KIND.GIT_REF || kind === WATCH_CONDITION_KIND.FILE_CHANGE) update({ id, kind, root_id: "" });
                else update({ id, kind: WATCH_CONDITION_KIND.TIMER, every_minutes: "" });
              };
              const switchMode = (next: string) => {
                if (mode() === next && row().delay_ms === undefined) return;
                if (next === "calendar") update({ id, kind: WATCH_CONDITION_KIND.TIMER, calendar: { days: ["weekdays"], times: "09:00" } });
                else if (next === "at") update({ id, kind: WATCH_CONDITION_KIND.TIMER, at: "" });
                else update({ id, kind: WATCH_CONDITION_KIND.TIMER, every_minutes: "" });
              };
              const days = () => row().calendar?.days ?? [];
              const preset = () => days().includes("every_day") ? "every_day" : days().includes("weekdays") ? "weekdays" : "custom";
              const setDays = (days: Day[]) => {
                const current = row();
                if (current.calendar) update({ ...current, calendar: { ...current.calendar, days } });
              };
              const selector = (): WatchGate => ({ ...row(), kind: row().kind === WATCH_CONDITION_KIND.GIT_REF ? WATCH_GATE_KIND.GIT_REF : WATCH_GATE_KIND.FILE_CHANGE });
              return (
                <div class="den-stage-activity-condition" data-testid={"standing-watch-condition-" + index()}>
                  <Show when={multiple()}>
                    <div class="den-stage-activity-heading">
                      {label()}
                      <DenButton variant="ghost" compact type="button" aria-label={"Remove " + label()}
                        onClick={() => remove(id, index())}>Remove</DenButton>
                    </div>
                  </Show>
                  <div class="den-stage-activity-columns">
                    <DenField label="Kind">
                      <DenSelect id={field("kind")} aria-label={label() + " kind"} aria-describedby={description("kind")}
                        options={kinds} value={row().kind} onValueChange={switchKind} />
                    </DenField>
                    <Show when={row().kind === WATCH_CONDITION_KIND.TIMER} fallback={
                      <WatchSelectorFields fields={props.fields} prefix={prefix} label={label()}
                        selector={selector()} onChange={next => update({ ...next, id })} />
                    }>
                      <DenField label="Schedule">
                        <DenSelect id={field("mode")} aria-label={label() + " timer mode"} aria-describedby={description("mode")}
                          options={modes} value={mode()} onValueChange={switchMode} />
                      </DenField>
                      <Show when={mode() === "every_minutes"}>
                        <DenField label="Every (minutes)">
                          <DenNumberInput id={field("minutes")} aria-label={label() + " interval minutes"}
                            aria-describedby={description("minutes")} min={EVERY_MINUTES.minimum} max={EVERY_MINUTES.maximum} step={1}
                            value={row().every_minutes ?? ""}
                            onInput={event => update({ ...row(), every_minutes: event.currentTarget.value })} />
                        </DenField>
                      </Show>
                      <Show when={mode() === "at"}>
                        <DenField label="Date and time">
                          <DenInput type="datetime-local" id={field("at")} aria-label={label() + " at time"}
                            aria-describedby={description("at")} value={localInput(row().at ?? "", props.zone)}
                            onInput={event => update({ ...row(), at: event.currentTarget.value })} />
                        </DenField>
                      </Show>
                      <Show when={mode() === "calendar"}>
                        <DenField label="Days">
                          <DenSelect id={field("days")} aria-label={label() + " calendar days"} aria-describedby={description("days")}
                            options={presets} value={preset()}
                            onValueChange={v => setDays(v === "every_day" || v === "weekdays" ? [v] : [])} />
                        </DenField>
                        <Show when={preset() === "custom"}>
                          <div class="den-stage-activity-wide den-stage-activity-days">
                            <For each={WEEKDAYS}>{day =>
                              <DenCheckbox checked={days().includes(day)}
                                onChange={event => setDays(event.currentTarget.checked ? [...days(), day] : days().filter(d => d !== day))}>
                                {DAY_LABELS[day]}
                              </DenCheckbox>
                            }</For>
                          </div>
                        </Show>
                        <DenField class="den-stage-activity-wide" label="Times (HH:MM, separated by commas)">
                          <DenInput id={field("times")} aria-label={label() + " calendar times"} aria-describedby={description("times")}
                            value={row().calendar?.times ?? ""}
                            onInput={event => update({ ...row(), calendar: { days: days(), times: event.currentTarget.value } })} />
                        </DenField>
                      </Show>
                    </Show>
                  </div>
                </div>
              );
            }}
          </ShowLatest>
        )}
      </For>
    </fieldset>
  );
}
