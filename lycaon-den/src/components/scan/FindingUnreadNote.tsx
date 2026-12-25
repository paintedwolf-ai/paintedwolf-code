import { Show } from "solid-js";
import type { FindingUnread } from "../../api/types.ts";
import { BOUNDARY_REASONS } from "../../files/source/source-command-window.ts";

/** Why a finding stays although its file was not scanned again. */
export function FindingUnreadNote(props: { unread: FindingUnread | undefined }) {
  return (
    <Show keyed when={props.unread}>
      {(unread) => (
        <section class="den-ledger-block" data-testid="finding-unread">
          <p class="den-ledger-block__title">Not checked again</p>
          <p class="den-ledger-absence">
            {`${unread.path === "." ? "The project folder" : unread.path} was left out of the scan: ${BOUNDARY_REASONS[unread.reason]}. The finding stays until it can be checked.`}
          </p>
        </section>
      )}
    </Show>
  );
}
