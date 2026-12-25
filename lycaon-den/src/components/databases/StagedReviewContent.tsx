import { For, Show } from "solid-js";
import type { DatabaseStagedReview } from "../../api/types.ts";
import { ApprovalFileChanges } from "../checkpoint/ApprovalFileChanges.tsx";

function cell(value: unknown) {
  if (value === null) return "NULL";
  return typeof value === "string" ? value : JSON.stringify(value);
}

/** Shows the rows each changed table will hold and the files that change with it. */
export function StagedReviewContent(props: { projectId: string; review: DatabaseStagedReview }) {
  return (
    <>
      <For each={props.review.sample}>{(table) => (
        <div class="my-1 max-w-full overflow-x-auto">
          <table class="text-left">
            <caption class="text-left">
              <bdi>{table.table}</bdi> after the change · {table.truncated
                ? `${table.sampled_rows.toLocaleString()} of ${table.total_rows.toLocaleString()} rows`
                : `${table.total_rows.toLocaleString()} rows`}
            </caption>
            <thead>
              <tr><For each={table.columns}>{(name) => <th scope="col" class="pr-3"><bdi>{name}</bdi></th>}</For></tr>
            </thead>
            <tbody>
              <For each={table.rows}>{(row) => (
                <tr><For each={row}>{(value) => <td class="max-w-64 truncate pr-3"><bdi>{cell(value)}</bdi></td>}</For></tr>
              )}</For>
            </tbody>
          </table>
        </div>
      )}</For>
      <ApprovalFileChanges projectId={props.projectId} checkpointId={props.review.digest} changes={props.review.file_changes} />
      <Show when={props.review.screened_count > 0}>
        <p>Hidden secrets: {props.review.screened_count.toLocaleString()}</p>
      </Show>
    </>
  );
}
