import { describe, expect, it, vi } from "vitest";
import { readFileSync } from "node:fs";
import { readSourceText } from "../../test/stylesheet-source.ts";
import { join } from "node:path";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { assertNamedControl } from "../../test/controls.ts";
import { SessionWorkflowLauncher } from "./SessionWorkflowLauncher.tsx";
import { sessionLauncherTiles } from "../../workflow/session-launcher-model.ts";
import type { WorkflowSummary } from "../../api/types.ts";

const catalog: WorkflowSummary[] = [
  { id: "plan", version: "1.0.0", name: "Plan", icon: "route", featured: true, description: "Research, expand, approve, then build." },
  {
    id: "recon-pack",
    version: "1.0.0",
    name: "Recon",
    icon: "radar",
    featured: true,
    requires_repo: true,
  },
];

describe("SessionWorkflowLauncher", () => {
  it("renders a tile per featured workflow plus a More tile", () => {
    render(() => (
      <SessionWorkflowLauncher
        tiles={sessionLauncherTiles(catalog, { hasRepo: true })}
        busy={false}
        onSelect={() => {}}
        onBrowseAll={() => {}}
      />
    ));
    const plan = screen.getByTestId("session-launcher-tile-plan");
    expect(plan).toBeTruthy();
    expect(plan.getAttribute("aria-label")).toBe("Plan");
    expect(screen.getByTestId("session-launcher-tile-recon-pack")).toBeTruthy();
    assertNamedControl(screen.getByTestId("session-launcher-more"), "button");
  });

  it("selects a workflow when an enabled tile is clicked", () => {
    const onSelect = vi.fn();
    render(() => (
      <SessionWorkflowLauncher
        tiles={sessionLauncherTiles(catalog, { hasRepo: true })}
        busy={false}
        onSelect={onSelect}
        onBrowseAll={() => {}}
      />
    ));
    fireEvent.click(screen.getByTestId("session-launcher-tile-plan"));
    expect(onSelect).toHaveBeenCalledWith(expect.objectContaining({ id: "plan" }));
  });

  it("marks the armed tile", () => {
    render(() => (
      <SessionWorkflowLauncher
        tiles={sessionLauncherTiles(catalog, { hasRepo: true })}
        busy={false}
        onSelect={() => {}}
        armedWorkflowId="plan"
        onBrowseAll={() => {}}
      />
    ));
    const plan = screen.getByTestId("session-launcher-tile-plan");
    expect(plan.getAttribute("aria-pressed")).toBe("true");
    expect(plan.classList.contains("den-session-launcher__tile--armed")).toBe(true);
  });

  it("disables a repo-oriented tile and shows the needs-repo affordance when no repo is attached", () => {
    const onSelect = vi.fn();
    render(() => (
      <SessionWorkflowLauncher
        tiles={sessionLauncherTiles(catalog, { hasRepo: false })}
        busy={false}
        onSelect={onSelect}
        onBrowseAll={() => {}}
      />
    ));
    const recon = screen.getByTestId("session-launcher-tile-recon-pack") as HTMLButtonElement;
    expect(recon.disabled).toBe(true);
    fireEvent.click(recon);
    expect(onSelect).not.toHaveBeenCalled();
  });

  it("marks workflows that need Agent while leaving read-only tiles available", () => {
    const onSelect = vi.fn();
    const tiles = sessionLauncherTiles(
      catalog.map((workflow) => ({ ...workflow, requires_agent: workflow.id === "plan" })),
      { hasRepo: true },
    );
    render(() => <SessionWorkflowLauncher tiles={tiles} busy={false} askMode onSelect={onSelect} />);
    const blocked = screen.getByRole("button", { name: "Plan — needs Agent" }) as HTMLButtonElement;
    expect(blocked.disabled).toBe(true);
    expect(blocked.textContent).toContain("Research, expand, approve, then build.");
    expect(blocked.getAttribute("data-tip")).toBe("Plan needs Agent.");
    expect(screen.getByText("Needs Agent")).toBeTruthy();
    fireEvent.click(blocked);
    expect(onSelect).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Recon" }));
    expect(onSelect).toHaveBeenCalledWith(expect.objectContaining({ id: "recon-pack" }));
  });

  it("opens the full catalog from the More tile", () => {
    const onBrowseAll = vi.fn();
    render(() => (
      <SessionWorkflowLauncher
        tiles={sessionLauncherTiles(catalog, { hasRepo: true })}
        busy={false}
        onSelect={() => {}}
        onBrowseAll={onBrowseAll}
      />
    ));
    fireEvent.click(screen.getByTestId("session-launcher-more"));
    expect(onBrowseAll).toHaveBeenCalled();
  });

  it("omits the More tile when onBrowseAll is not provided", () => {
    render(() => (
      <SessionWorkflowLauncher
        tiles={sessionLauncherTiles(catalog, { hasRepo: true })}
        busy={false}
        onSelect={() => {}}
        heading="Start a supporting workflow"
      />
    ));
    expect(screen.queryByTestId("session-launcher-more")).toBeNull();
    expect(screen.getByText("Start a supporting workflow")).toBeTruthy();
  });
});

describe("tile grid reflow", () => {
  const launcherCss = () =>
    readSourceText(join(import.meta.dirname, "../../chat-utilities.css"), "utf8");

  const ruleBody = (css: string, selector: string) => {
    const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    return css.match(new RegExp(`${escaped}\\s*\\{([^}]*)\\}`))?.[1];
  };

  it("keeps tiles on one row that can shrink to the glyph", () => {
    const css = launcherCss();
    const launcher = ruleBody(css, ".den-session-launcher");
    expect(launcher, "launcher container rule missing").toBeTruthy();
    expect(launcher).toMatch(/container-type:\s*inline-size/);
    expect(launcher).toMatch(/container-name:\s*den-session-launcher/);

    const grid = ruleBody(css, ".den-session-launcher__grid");
    expect(grid, "launcher grid rule missing").toBeTruthy();
    expect(grid).toMatch(/display:\s*flex/);
    expect(grid).toMatch(/flex-wrap:\s*nowrap/);
    expect(css).not.toMatch(
      /\.den-session-launcher__grid\s*\{[^}]*grid-template-columns/,
    );
    // Grid layout is independent of tile count.
    expect(css).not.toMatch(/--session-launcher-columns/);
    const tsx = readFileSync(
      join(import.meta.dirname, "SessionWorkflowLauncher.tsx"),
      "utf8",
    );
    expect(tsx).not.toMatch(/--session-launcher-columns/);
    const tile = ruleBody(css, ".den-session-launcher__tile");
    expect(tile, "launcher tile rule missing").toBeTruthy();
    expect(tile).toMatch(/flex:\s*1 1 0/);
    expect(tile).toMatch(/min-width:/);
    expect(tile).toMatch(/container-type:\s*inline-size/);
    expect(tile).toMatch(/container-name:\s*den-session-launcher-tile/);
    expect(css).not.toMatch(/container-type:\s*normal/);

    // Verify rendered DOM matches the container-query class hierarchy and keeps accessible names.
    const { container } = render(() => (
      <SessionWorkflowLauncher
        tiles={sessionLauncherTiles(
          catalog.map((w) => ({ ...w, requires_agent: w.id === "plan" })),
          { hasRepo: true },
        )}
        busy={false}
        askMode
        onSelect={() => {}}
        onBrowseAll={() => {}}
      />
    ));
    const root = container.querySelector(".den-session-launcher");
    expect(root).toBeTruthy();
    const gridEl = root?.querySelector(".den-session-launcher__grid");
    expect(gridEl).toBeTruthy();
    const tileEls = Array.from(gridEl?.querySelectorAll(".den-session-launcher__tile") ?? []);
    expect(tileEls.length).toBe(3);
    for (const el of tileEls) {
      expect(el.getAttribute("aria-label")).toBeTruthy();
      expect(el.querySelector(".den-session-launcher__tile-head")).toBeTruthy();
      expect(el.querySelector(".den-session-launcher__tile-icon")).toBeTruthy();
      expect(el.querySelector(".den-session-launcher__tile-title")).toBeTruthy();
    }
    expect(gridEl?.querySelector(".den-session-launcher__tile-desc")).toBeTruthy();
    expect(gridEl?.querySelector(".den-workflow-needs-badge[data-needs-agent]")).toBeTruthy();
  });

  it("hides the label when a tile is down to the glyph", () => {
    const css = launcherCss();
    const tileTiers = css.matchAll(
      /@container den-session-launcher-tile \(max-width:\s*[\d.]+rem\)\s*\{([\s\S]*?)\n\}/g,
    );
    const tierBodies = Array.from(tileTiers, ([, rules]) => rules ?? "");
    const badgeHide = tierBodies.find((rules) => rules.includes(".den-workflow-needs-badge[data-needs-agent]"));
    expect(badgeHide, "narrow tile badge-hiding tier missing").toBeTruthy();
    expect(badgeHide).toMatch(/display:\s*none/);

    const iconOnly = tierBodies.find((rules) => rules.includes(".den-session-launcher__tile-title"));
    expect(iconOnly, "icon-only tile tier missing").toBeTruthy();
    expect(iconOnly).toMatch(/display:\s*none/);
    expect(iconOnly).toMatch(/\.den-session-launcher__tile-desc/);
    expect(iconOnly).toMatch(/justify-content:\s*center/);
  });

  it("condenses the tile frame at the narrowest chat column", () => {
    const css = launcherCss();
    const mediumTier = css.match(
      /@container den-session-launcher \(max-width:\s*48rem\)\s*\{([\s\S]*?)\n\}/,
    )?.[1];
    expect(mediumTier, "medium launcher tier missing").toBeTruthy();
    expect(mediumTier).toMatch(/\.den-session-launcher__tile-desc[\s\S]*display:\s*none/);

    const tier = css.match(
      /@container den-session-launcher \(max-width:\s*30rem\)\s*\{([\s\S]*?)\n\}/,
    )?.[1];
    expect(tier, "narrow launcher tier missing").toBeTruthy();
    expect(tier).not.toMatch(/grid-template-columns/);
    expect(tier).toMatch(/min-width:\s*calc\(20px \+ 14px\)/);
    // Rem thresholds scale both layouts with the text size.
    expect(tier).not.toMatch(/max-width:\s*\d+px/);
    expect(tier).toMatch(/\.den-session-launcher__tile-icon\s*\{/);
  });
});
