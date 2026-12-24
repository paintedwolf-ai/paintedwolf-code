import { For, Show } from "solid-js";

export type RefusedPart = { label: string; reason: string; detail?: string; code?: string };

type Props = { testId: string; heading: string; hint: string; parts: RefusedPart[] };

/** What the host could not use from a file, each with its reason. */
export function RefusedParts(props: Props) {
  return (
    <Show when={props.parts.length > 0}>
      <section class="den-approvals-block" role="alert" data-testid={props.testId}>
        <h3 class="den-settings-overline">{props.heading}</h3>
        <p class="den-settings-hint">{props.hint}</p>
        <ul class="den-approval-policy-list">
          <For each={props.parts}>
            {(part, index) => (
              <li
                class="den-approval-policy-rule"
                data-testid={`${props.testId}-row-${index()}`}
                data-code={part.code}
              >
                <div class="den-approval-policy-rule__head">
                  <code>{part.label}</code>
                </div>
                <p class="den-settings-hint">{part.reason}</p>
                <Show when={part.detail}>
                  <p class="den-settings-hint">{part.detail}</p>
                </Show>
              </li>
            )}
          </For>
        </ul>
      </section>
    </Show>
  );
}
