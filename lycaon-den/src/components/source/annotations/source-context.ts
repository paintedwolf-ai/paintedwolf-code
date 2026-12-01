import { createComponent, createContext, useContext, type Accessor, type ParentProps } from "solid-js";
import type { ResolveProjectRoot } from "../../../api/project-path.ts";

/** Supplies project and overlay identity to rendered source links. */
export type SourceContextValue = {
  projectId: string;
  /** Roots with wire ids — Reveal and Add to chat need real root identity. */
  rootRefs?: readonly ResolveProjectRoot[];
  /** Write worker whose overlay holds these paths until promote. */
  jobId?: string;
};

const SourceContext = createContext<Accessor<SourceContextValue> | null>(null);

export function SourceContextProvider(props: ParentProps<{ value: SourceContextValue }>) {
  return createComponent(SourceContext, {
    value: () => props.value,
    get children() { return props.children; },
  });
}

export function useSourceContext(): Accessor<SourceContextValue | undefined> {
  return useContext(SourceContext) ?? (() => undefined);
}
