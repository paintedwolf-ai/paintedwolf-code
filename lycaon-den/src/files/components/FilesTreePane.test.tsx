import { fireEvent, render, screen } from "@solidjs/testing-library";
import { createSignal, flush, onCleanup } from "solid-js";
import { expect, it } from "vitest";
import { createAppStore } from "../../store/app-state.ts";
import type { LifecycleHooks } from "../commands/project-files-lifecycle.ts";
import { createSourceHistoryCommands } from "../history/project-files-history.ts";
import {
  getFilesStagePaneMode,
  subscribeFilesStagePaneMode,
} from "../review/review-pane.ts";
import { FilesTreePane } from "./FilesTreePane.tsx";
import { briefingSelectionForBuffer } from "./file-briefing-target.ts";

it("retains both scroll hosts when Files and Review exchange visibility", () => {
  const projectId = "files-tree-pane";
  const appStore = createAppStore();
  render(() => {
    const [mode, setMode] = createSignal(getFilesStagePaneMode(projectId));
    onCleanup(subscribeFilesStagePaneMode((id) => {
      if (id === projectId) setMode(getFilesStagePaneMode(id));
    }));
    const lifecycleHooks = (): LifecycleHooks => ({
      guardDirtyUnderPath: async () => "cancel",
      confirmChange: () => {},
      rootLabelFor: (rootId) => rootId,
    });
    const history = createSourceHistoryCommands({
      client: () => null,
      projectId: () => projectId,
      sourceSessionId: () => undefined,
      lifecycleHooks,
    });
    return (
      <FilesTreePane
        appStore={appStore}
        projectId={projectId}
        client={null}
        paneMode={mode()}
        hidden={false}
        style={undefined}
        history={history}
        lifecycleHooks={lifecycleHooks}
        walkInitialFile={null}
        summarySelection={briefingSelectionForBuffer(null, null, undefined)}
        onOpenSummaryLocation={() => {}}
        review={<p>Review changes</p>}
        tree={<p>Project files</p>}
      />
    );
  });

  const files = screen.getByTestId("files-tree-scroll-frame");
  const review = screen.getByTestId("files-review-scroll");
  const scroll = screen.getByTestId("files-tree-scroll");
  expect(files.hidden).toBe(false);
  expect(review.hidden).toBe(true);
  scroll.scrollTop = 48;

  fireEvent.click(screen.getByTestId("files-pane-review"));
  flush();
  expect(files.hidden).toBe(true);
  expect(files.hasAttribute("inert")).toBe(true);
  expect(files.getAttribute("aria-hidden")).toBe("true");
  expect(review.hidden).toBe(false);
  expect(review.hasAttribute("inert")).toBe(false);

  fireEvent.click(screen.getByTestId("files-pane-files"));
  flush();
  expect(files.hidden).toBe(false);
  expect(files.hasAttribute("inert")).toBe(false);
  expect(review.hidden).toBe(true);
  expect(screen.getByTestId("files-tree-scroll")).toBe(scroll);
  expect(screen.getByTestId("files-review-scroll")).toBe(review);
  expect(scroll.scrollTop).toBe(48);
});
