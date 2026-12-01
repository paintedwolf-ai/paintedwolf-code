import { render, screen } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { expect, it } from "vitest";
import { focusRegion, isFocusRegionMounted } from "../../shortcuts/focus-region.ts";
import { createAppStore } from "../../store/app-state.ts";
import { ShellStageColumn } from "./ShellColumns.tsx";

it("forwards context entry to the mounted stage and releases the region when the column unmounts", () => {
  const [occupied, setOccupied] = createSignal(true);
  const idle = () => undefined;
  const view = render(() => (
    <ShellStageColumn
      occupied={occupied()}
      stageId="files"
      stack={{
        keys: () => [], presence: () => "idle", pending: () => null,
        displayed: () => null, generation: () => 0, markReady: idle, withdraw: idle,
      }}
      back={null}
      edges={{
        nav: { collapsed: false, automatic: false, side: "left", onExpand: idle },
        conversation: {
          collapsed: false, side: "right", onExpand: idle, hiddenWhenNarrow: false,
          onWiden: idle, widenRefusals: () => 0,
        },
      }}
      windowEdges={[]}
      appStore={createAppStore()}
      sessionTabs={{ sessionId: () => null, openTab: () => null, selectTab: idle, showConversation: idle }}
      workers={{ selectedWorkerId: () => null, openWorkers: idle, worklogOpen: () => false, openWorklog: idle }}
      notifications={<><button>Other stage control</button><input class="cm-content" aria-label="Editor" /></>}
      waitingVisible={false}
      preparation={undefined}
      onReady={idle}
    >
      {() => null}
    </ShellStageColumn>
  ));

  const editor = screen.getByRole("textbox", { name: "Editor" });
  const column = screen.getByRole("main", { name: "Stage" }).parentElement!;
  column.focus();
  expect(document.activeElement).toBe(column);
  screen.getByRole("button", { name: "Other stage control" }).focus();
  expect(focusRegion("context")).toBe(true);
  expect(document.activeElement).toBe(editor);

  flush(() => setOccupied(false));
  expect(isFocusRegionMounted("context")).toBe(false);
  expect(focusRegion("context")).toBe(false);
  flush(() => setOccupied(true));
  expect(focusRegion("context")).toBe(true);
  const remountedEditor = screen.getByRole("textbox", { name: "Editor" });
  expect(remountedEditor).not.toBe(editor);
  expect(document.activeElement).toBe(remountedEditor);

  view.unmount();
  expect(focusRegion("context")).toBe(false);
});
