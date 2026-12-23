import { Show, createEffect, untrack } from "solid-js";
import type { WatchGate } from "../../api/types.ts";
import { WATCH_GATE_KIND } from "../../api/vocab.generated.ts";
import { boundFolder, type Folder } from "../../watches/watch-selectors.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import { DenField } from "../primitives/DenField.tsx";
import { DenInput } from "../primitives/DenInput.tsx";
import { DenSelect } from "../primitives/DenSelect.tsx";

export type WatchFields = {
  id: (field: string) => string;
  describedBy: (field: string) => string | undefined;
  folders: readonly Folder[] | undefined;
  folderError?: string;
  retry: () => void;
};

type Props = {
  fields: WatchFields;
  prefix: string;
  label: string;
  selector: WatchGate;
  onChange: (selector: WatchGate) => void;
};

/** An empty binding marks a new selector awaiting its first successful projection. */
export function WatchSelectorFields(props: Props) {
  const folders = () => props.fields.folders;
  const root = () => boundFolder(folders() ?? [], props.selector.root_id);
  const options = () => {
    const choices = (folders() ?? []).map(folder => ({
      value: folder.id,
      label: folder.label + " · " + folder.path,
      disabled: !boundFolder(folders() ?? [], folder.id),
    }));
    const raw = props.selector.root_id;
    if (raw && !root() && !choices.some(option => option.value === raw)) {
      choices.unshift({ value: raw, label: raw + " (unavailable)", disabled: true });
    }
    return choices;
  };
  createEffect(
    () => [folders(), props.selector.root_id] as const,
    ([available, binding]) => {
      if (!available || binding !== "") return;
      const only = available.length === 1 ? available[0] : undefined;
      untrack(() => props.onChange({ ...props.selector, root_id: only?.id }));
    },
  );
  const field = (name: string) => props.prefix + "-" + name;
  return (
    <>
      <DenField label="Folder">
        <DenSelect id={props.fields.id(field("root"))} aria-label={props.label + " folder"}
          aria-describedby={props.fields.describedBy(field("root"))}
          placeholder={folders() ? "Choose a folder" : "Loading folders…"}
          options={options()} value={root()?.id ?? props.selector.root_id}
          onValueChange={root_id => props.onChange({ ...props.selector, root_id })} />
      </DenField>
      <Show when={props.selector.kind === WATCH_GATE_KIND.GIT_REF} fallback={
        <>
          <DenField label="Relative path">
            <DenInput id={props.fields.id(field("path"))} aria-label={props.label + " file path"}
              aria-describedby={props.fields.describedBy(field("path"))} value={props.selector.path ?? ""}
              onInput={event => props.onChange({ ...props.selector, path: event.currentTarget.value })} />
          </DenField>
          <DenField label="Glob (optional)">
            <DenInput id={props.fields.id(field("glob"))} aria-label={props.label + " glob"}
              aria-describedby={props.fields.describedBy(field("glob"))} value={props.selector.glob ?? ""}
              onInput={event => props.onChange({ ...props.selector, glob: event.currentTarget.value })} />
          </DenField>
        </>
      }>
        <DenField label="Full ref">
          <DenInput id={props.fields.id(field("ref"))} aria-label={props.label + " Git ref"}
            placeholder="refs/heads/main" aria-describedby={props.fields.describedBy(field("ref"))}
            value={props.selector.ref ?? ""}
            onInput={event => props.onChange({ ...props.selector, ref: event.currentTarget.value })} />
        </DenField>
      </Show>
      <Show when={props.fields.folderError || (folders() && !root())}>
        <div class="den-stage-activity-wide" role="status">
          {props.fields.folderError || (props.selector.root_id
            ? "This folder is missing or ambiguous. Choose an attached folder."
            : "Choose an attached project folder.")}
          <DenButton variant="link" type="button" onClick={props.fields.retry}>Retry</DenButton>
        </div>
      </Show>
    </>
  );
}
