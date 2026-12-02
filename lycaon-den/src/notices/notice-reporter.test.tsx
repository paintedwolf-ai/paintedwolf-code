import { Show, createSignal, flush } from "solid-js";
import { render, screen } from "@solidjs/testing-library";
import { expect, it } from "vitest";
import { APP_SCOPE } from "./notice-scope.ts";
import { NoticeReporterProvider, useNotices, useNoticesOptional } from "./notice-reporter.tsx";
import { createNoticeStore } from "./notice-store.ts";

it("uses the active stage reporter and allows standalone controls without one", () => {
  const reporter = createNoticeStore().reporterFor(APP_SCOPE);
  function Standalone() {
    useNoticesOptional();
    return <span>Standalone control</span>;
  }
  function Scoped() {
    expect(useNotices()).toBe(reporter);
    expect(useNoticesOptional()).toBe(reporter);
    return <span>Scoped control</span>;
  }
  render(() => <>
    <Standalone />
    <NoticeReporterProvider reporter={reporter}><Scoped /></NoticeReporterProvider>
  </>);
  expect(screen.getByText("Standalone control")).toBeTruthy();
  expect(screen.getByText("Scoped control")).toBeTruthy();
});


it("captures each reporter from the stage visible when its consumer mounts", () => {
  const first = createNoticeStore().reporterFor(APP_SCOPE);
  const second = createNoticeStore().reporterFor(APP_SCOPE);
  const captured: (typeof first)[] = [];
  const [reporter, setReporter] = createSignal(first);
  const [showAdditional, setShowAdditional] = createSignal(false);
  function Capture() {
    captured.push(useNotices());
    return null;
  }
  render(() => (
    <NoticeReporterProvider reporter={reporter()}>
      <Capture />
      <Show when={showAdditional()}><Capture /></Show>
    </NoticeReporterProvider>
  ));
  setReporter(second);
  setShowAdditional(true);
  flush();
  expect(captured).toHaveLength(2);
  expect(captured[0]).toBe(first);
  expect(captured[1]).toBe(second);
});
