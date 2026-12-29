// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { cleanup, render, screen } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ShellStageColumn } from "./components/shell/ShellColumns.tsx";
import { STAGE_RENDER_FAILED_CODE } from "./components/shell/StageErrorBoundary.tsx";
import { createAppStore } from "./store/app-state.ts";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");

describe("shell contract", () => {
  afterEach(cleanup);

  it("package.json must not list external SDK transport dependencies", () => {
    const pkg = JSON.parse(
      readFileSync(join(root, "package.json"), "utf8"),
    ) as { dependencies?: Record<string, string> };
    for (const dep of Object.keys(pkg.dependencies ?? {})) {
      expect(dep).not.toMatch(/@.*\/sdk$/);
    }
  });

  // A failing stage must be contained when mounted rather than tearing down the shell column.
  it("contains a failing mounted stage inside ShellStageColumn without losing stage chrome", () => {
    const logged = vi.spyOn(console, "error").mockImplementation(() => {});
    const idle = () => undefined;
    try {
      const view = render(() => (
        <ShellStageColumn
          occupied={true}
          stageId="files"
          stack={{
            keys: () => ["stage:proj:files"],
            presence: () => "active",
            pending: () => null,
            displayed: () => "stage:proj:files",
            prepared: () => true,
            generation: () => 0,
            markReady: idle,
            withdraw: idle,
          }}
          back={null}
          edges={{
            nav: { collapsed: false, automatic: false, side: "left", onExpand: idle },
            conversation: {
              collapsed: false,
              side: "right",
              onExpand: idle,
              hiddenWhenNarrow: false,
              onWiden: idle,
              widenRefusals: () => 0,
            },
          }}
          windowEdges={[]}
          appStore={createAppStore()}
          sessionTabs={{ sessionId: () => null, openTab: () => null, selectTab: idle, showConversation: idle }}
          workers={{ selectedWorkerId: () => null, openWorkers: idle, worklogOpen: () => false, openWorklog: idle }}
          notifications={<div data-testid="shell-column-chrome" />}
          waitingVisible={false}
          preparation={undefined}
          onReady={idle}
        >
          {() => {
            throw new Error("mounted stage exploded");
          }}
        </ShellStageColumn>
      ));

      const stageMain = screen.getByRole("main", { name: "Stage" });
      const stop = stageMain.querySelector('[data-testid="critical-stop"]');
      expect(stop).not.toBeNull();
      expect(stop?.getAttribute("data-code")).toBe(STAGE_RENDER_FAILED_CODE);
      expect(stop?.textContent).toContain("mounted stage exploded");
      expect(view.getByTestId("shell-column-chrome")).toBeTruthy();
      expect(logged).toHaveBeenCalled();
    } finally {
      logged.mockRestore();
    }
  });
});
