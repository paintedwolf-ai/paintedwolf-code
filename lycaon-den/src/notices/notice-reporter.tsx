import { createComponent, createContext, untrack, useContext, type Accessor } from "solid-js";
import type { JSX } from "@solidjs/web";
import type { NoticeReporter } from "./notice-store.ts";

/** A scoped reporter captured when the operation starts. */
const NoticeReporterContext = createContext<Accessor<NoticeReporter> | null>(null);

export function NoticeReporterProvider(props: {
  reporter: NoticeReporter;
  children: JSX.Element;
}): JSX.Element {
  return createComponent(NoticeReporterContext, {
    value: () => props.reporter,
    get children() { return props.children; },
  });
}

/** The enclosing reporter; throws when there is none. The provider is installed once per stage. */
export function useNotices(): NoticeReporter {
  const reporter = useContext(NoticeReporterContext);
  if (!reporter) {
    throw new Error("useNotices requires a NoticeReporterProvider ancestor");
  }
  return untrack(reporter, false);
}

/** Discards reports. Shared so the optional path allocates nothing per call. */
const NO_REPORTER: NoticeReporter = Object.freeze({
  reportError: () => {},
  publish: () => {},
});

/**
 * The enclosing reporter, or a no-op when there is none. For components rendered
 * both under and outside a provider (the transcript row in the worker drawer and a11y harnesses).
 */
export function useNoticesOptional(): NoticeReporter {
  const reporter = useContext(NoticeReporterContext);
  return reporter ? untrack(reporter, false) : NO_REPORTER;
}
