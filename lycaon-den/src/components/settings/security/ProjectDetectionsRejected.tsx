import { For, Show } from "solid-js";
import type { LycaonClient } from "../../../api/client.ts";
import { createSurfaceQuery } from "../../../ui/surface-query.ts";
import { DETECTIONS_COPY } from "../../../settings/security/approvals-settings-copy.ts";

type Props = { client: LycaonClient; projectId: string };

/** Entries of a project's detection-packs.yaml the host could not apply. */
export function ProjectDetectionsRejected(props: Props) {
  const query = createSurfaceQuery({
    name: "project-detection-packs",
    source: () => ({ client: props.client, key: props.projectId }),
    load: ({ client, key }) => client.listDetectionPacks(key),
  });
  const rejected = () => Object.values(query.value()?.rejected ?? {});

  return (
    <>
      <Show when={query.error() !== undefined}>
        <p class="den-settings-warn" data-testid="detection-rejected-load-error" role="alert">
          {DETECTIONS_COPY.loadError}
        </p>
      </Show>
      <Show when={rejected().length > 0}>
        <section class="den-approvals-block" role="alert" data-testid="detection-rejected">
          <h3 class="den-settings-overline">{DETECTIONS_COPY.rejectedHeading}</h3>
          <p class="den-settings-hint">{DETECTIONS_COPY.rejectedHint}</p>
          <ul class="den-approval-policy-list">
            <For each={rejected()}>
              {(row, index) => (
                <li
                  class="den-approval-policy-rule"
                  data-testid={`detection-rejected-row-${index()}`}
                  data-code={row.code}
                >
                  <div class="den-approval-policy-rule__head">
                    <code>{DETECTIONS_COPY.rejectedRowLabel(row.id ?? "", row.code)}</code>
                  </div>
                  <p class="den-settings-hint">{DETECTIONS_COPY.rejectedReason(row.code)}</p>
                  <Show when={row.detail}>
                    <p class="den-settings-hint">{row.detail}</p>
                  </Show>
                </li>
              )}
            </For>
          </ul>
        </section>
      </Show>
    </>
  );
}
