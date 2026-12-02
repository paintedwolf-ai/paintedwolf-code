import { createContext, onCleanup, useContext, type Accessor } from "solid-js";
import type { JSX } from "@solidjs/web";
import type { ParticipantReport, Preparation } from "./presentation.ts";

const PresentationContext = createContext<Preparation | null>(null);

export function PresentationProvider(props: { preparation: Preparation; children: JSX.Element }) {
  return <PresentationContext value={props.preparation}>{props.children}</PresentationContext>;
}

/** Registers synchronously, before a parent can publish its first frame. */
export function usePresentationParticipant(
  name: string,
  ready: Accessor<boolean>,
  report?: ParticipantReport,
): void {
  const preparation = useContext(PresentationContext);
  if (preparation) onCleanup(preparation.register(name, ready, report));
}
