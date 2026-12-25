import { For } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { archives } from "./DatabaseArchiveActions.tsx";
import { copies } from "./InvestigationActions.tsx";

/** Says how submitted requests stand while the chat may not save, when none can be started or checked. */
export function ReadOnlyRequestStatus(props: { requestKey: string; client: LycaonClient }) {
  const standing = () => [archives, copies].flatMap((requests) => {
    const request = requests.at(props.requestKey);
    if (!request) return [];
    const { state, message, running } = request.value;
    if (state === "ended") return [message];
    if (state === "reviewing" || state === "reviewed") return [];
    if (request.waitsFor(props.client)) return [running];
    return request.open ? [`${message || "Its answer was lost."} The receipt can be checked once this chat can save changes again.`] : [];
  });
  return <div role="status"><For each={standing()}>{(text) => <p>{text}</p>}</For></div>;
}
