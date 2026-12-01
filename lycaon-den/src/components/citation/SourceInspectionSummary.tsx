import { For, Show } from "solid-js";
import type { CitationGroundingEvidenceRecord, SourceInspectionBasis } from "../../api/types.ts";

function location(row: CitationGroundingEvidenceRecord): string {
  const path = row.path ?? "";
  const start = row.line ?? 0;
  const end = row.line_end ?? 0;
  if (!start) return path;
  return end > start ? `${path}:${start}–${end}` : `${path}:${start}`;
}

export function SourceInspectionSummary(props: { basis: SourceInspectionBasis }) {
  const current = () => props.basis.inspected ?? [];
  const reused = () => props.basis.reused ?? [];
  return (
    <Show when={current().length + reused().length} fallback={<small>No new sources inspected</small>}>
      <details class="den-source-inspection">
        <summary>
          <span class="den-disclosure-caret" aria-hidden="true" />
          {current().length ? "Sources inspected this turn" : "Earlier sources reused"}
        </summary>
        <ul>
          <For each={current()}>{row => <li>{location(row)} <small>{row.kind}</small></li>}</For>
          <For each={reused()}>{row => <li>{location(row)} <small>reused {row.kind}</small></li>}</For>
        </ul>
        <Show when={props.basis.omitted}><small>{props.basis.omitted} additional locations</small></Show>
      </details>
    </Show>
  );
}
