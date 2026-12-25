import { Show, createMemo } from "solid-js";
import type { StandingWatch } from "../../api/types.ts";
import { WATCH_CONDITION_KIND } from "../../api/vocab.generated.ts";
import { useNow } from "../../time/now.ts";
import { prepareConditions } from "../../watches/watch-conditions.ts";
import type { WatchDraft } from "../../watches/watch-draft.ts";
import { formatStandingStateLabel, isValidTimeZone } from "../../watches/watch-format.ts";
import { scheduleKey } from "../../watches/watch-schedule-key.ts";
import { formatRunInTimeZone, previewNextRuns, type StandingWatchEditorSeed } from "../../watches/watch-schedule-preview.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import { DenField } from "../primitives/DenField.tsx";
import { DenInput } from "../primitives/DenInput.tsx";
import { ThemeIcon } from "../primitives/ThemeIcon.tsx";
import type { WatchFields } from "./WatchSelectorFields.tsx";

type Props = {
  draft: WatchDraft;
  seed: StandingWatchEditorSeed;
  basis?: StandingWatch;
  fields: WatchFields;
  editing: boolean;
  edit: () => void;
  change: (timeZone: string) => void;
};

export function WatchPreview(props: Props) {
  const now = useNow("minute");
  const zone = () => props.draft.timeZone.trim();
  const valid = () => isValidTimeZone(zone());
  const hasEvents = () => props.draft.conditions.some(c => c.kind !== WATCH_CONDITION_KIND.TIMER);
  const key = createMemo(() => JSON.stringify([zone(), props.draft.conditions]));
  const anchor = createMemo(() => {
    key();
    return Date.now();
  });
  const estimate = createMemo(() => {
    if (!valid()) return "Enter an IANA time zone.";
    const timers = props.draft.conditions.filter(c => c.kind === WATCH_CONDITION_KIND.TIMER);
    const basis = props.basis;
    if (!timers.length) {
      if (basis && props.seed.mode === "edit" && !props.draft.enable && basis.state !== "enabled") {
        return formatStandingStateLabel(basis.state, basis.state_reason);
      }
      return "When a matching change occurs";
    }
    const conditions = prepareConditions(timers, zone(), now(), []);
    if ("field" in conditions) return conditions.reason;
    const events = props.draft.conditions.filter(c => c.kind !== WATCH_CONDITION_KIND.TIMER).map(({ kind, root_id, ref, path, glob }) =>
      ({ kind, root_id, ref, path, glob }));
    const unchanged = props.seed.mode === "edit" && !props.draft.enable && props.seed.timeZone === zone() &&
      scheduleKey(props.seed.conditions) === scheduleKey([...conditions, ...events]);
    if (basis && unchanged) {
      if (basis.state !== "enabled") return formatStandingStateLabel(basis.state, basis.state_reason);
      const next = Date.parse(basis.next_run_at ?? "");
      return next > now() ? "Next run · " + formatRunInTimeZone(next, zone()) : "Next run unavailable";
    }
    const runs = previewNextRuns(conditions, zone(), anchor(), now());
    return runs.length ? "Estimated runs · " + runs.map(ms => formatRunInTimeZone(ms, zone())).join(" · ")
      : "Estimated runs unavailable";
  });
  return (
    <>
      <div class="den-stage-activity-preview" data-testid="standing-watch-next-runs">
        <ThemeIcon slot="recents" />
        <span>{estimate()}{hasEvents() && props.draft.conditions.some(c => c.kind === WATCH_CONDITION_KIND.TIMER) ? " · Or a matching change" : ""}</span>
        <DenButton type="button" variant="link" compact onClick={props.edit} aria-expanded={props.editing}>
          {zone() || "Set time zone"}
        </DenButton>
      </div>
      <Show when={props.editing}>
        <DenField label="Time zone">
          <DenInput id={props.fields.id("zone")} aria-describedby={props.fields.describedBy("zone")}
            data-testid="standing-watch-timezone-input" value={props.draft.timeZone}
            onInput={event => props.change(event.currentTarget.value)} />
        </DenField>
      </Show>
    </>
  );
}
