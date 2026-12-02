import { render, screen } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { expect, it } from "vitest";
import { SourceContextProvider, useSourceContext, type SourceContextValue } from "./source-context.ts";

it("updates source identity for a retained consumer when its project changes", () => {
  const [source, setSource] = createSignal<SourceContextValue>({ projectId: "before", jobId: "old-worker" });
  function LinkTarget() {
    const context = useSourceContext();
    return <output aria-label="Source identity">{context()?.projectId}/{context()?.jobId}</output>;
  }

  render(() => <SourceContextProvider value={source()}><LinkTarget /></SourceContextProvider>);
  const target = screen.getByLabelText("Source identity");
  expect(target.textContent).toBe("before/old-worker");
  setSource({ projectId: "after", jobId: "new-worker" });
  flush();
  expect(screen.getByLabelText("Source identity")).toBe(target);
  expect(target.textContent).toBe("after/new-worker");
});
