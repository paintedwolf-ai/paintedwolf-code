import { readFileSync } from "node:fs";
import { loaded } from "../../store/load-state.ts";
import { join } from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render } from "@solidjs/testing-library";
import { HomeView } from "./HomeView.tsx";

const homeAlignmentCss = readFileSync(
  join(import.meta.dirname, "home-alignment.css"),
  "utf8",
);

const { customChrome } = vi.hoisted(() => ({
  customChrome: vi.fn(() => true),
}));

vi.mock("../../platform/runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/runtime.ts")>()),
  usesCustomWindowChrome: () => customChrome(),
  tauriDragRegionProps: () => (customChrome() ? { "data-tauri-drag-region": "" } : {}),
}));

afterEach(() => {
  cleanup();
  customChrome.mockReturnValue(true);
  document.head.replaceChildren();
});

function renderHome() {
  return render(() => (
    <HomeView
      summaries={[]}
      section="recents"
      registry={loaded(null)}
      onSubmitIdea={() => true}
      onOpenFolder={() => undefined}
      onCloneRepo={() => undefined}
      onOpenProject={() => undefined}
      onToggleStar={() => undefined}
      onRename={() => undefined}
      onAttachFolder={() => undefined}
      onPromote={() => undefined}
      onDelete={() => undefined}
    />
  ));
}

describe("HomeView custom chrome", () => {
  it("renders an active draggable chrome surface only when custom window chrome is enabled", () => {
    const style = document.createElement("style");
    style.textContent = homeAlignmentCss;
    document.head.appendChild(style);

    const { container } = renderHome();
    const dragSurface = container.querySelector<HTMLElement>(".home-view__chrome-drag");
    expect(dragSurface).not.toBeNull();
    expect(dragSurface?.hasAttribute("data-tauri-drag-region")).toBe(true);
    expect(dragSurface?.nextElementSibling?.classList).toContain(
      "home-view__notices",
    );
    const computed = getComputedStyle(dragSurface!);
    expect(computed.position).toBe("absolute");
    expect(computed.height).toBe("var(--home-view-top-inset)");
    expect(computed.cursor).toBe("default");
    cleanup();

    customChrome.mockReturnValue(false);
    const withoutCustomChrome = renderHome();
    expect(withoutCustomChrome.container.querySelector(".home-view__chrome-drag")).toBeNull();
  });
});
