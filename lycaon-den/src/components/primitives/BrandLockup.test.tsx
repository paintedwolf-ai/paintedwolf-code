// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { render } from "@solidjs/testing-library";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { BrandLockup } from "./BrandLockup.tsx";
import { STOCK_FRAME } from "../../contributions/stock-frame.generated.ts";
import { applyTheme, clearTheme, STOCK_LIGHT_THEME } from "../../contributions/theme-application.ts";

const GLOBAL_COMPONENTS_CSS = readFileSync(
  join(dirname(fileURLToPath(import.meta.url)), "..", "..", "global-components.css"),
  "utf8",
);

describe("BrandLockup mounted surface and visibility", () => {
  let styleEl: HTMLStyleElement | undefined;

  afterEach(() => {
    clearTheme();
    styleEl?.remove();
    styleEl = undefined;
  });

  it("paints plate and bars via theme CSS variables and hides via visibility without display:none", () => {
    styleEl = document.createElement("style");
    styleEl.textContent = GLOBAL_COMPONENTS_CSS;
    document.head.appendChild(styleEl);

    const daylight = STOCK_FRAME.themes.find((t) => t.id === STOCK_LIGHT_THEME)!;
    const { container } = render(() => <BrandLockup />);
    const svg = container.querySelector("svg")!;
    expect(svg).toBeTruthy();

    const plate = svg.querySelector("rect")!;
    const barsGroup = svg.querySelector("g")!;
    expect(plate.getAttribute("fill")).toBe("var(--den-brand-field)");
    expect(barsGroup.getAttribute("fill")).toBe("var(--den-brand-glyph-mark)");
    expect(svg.innerHTML).not.toMatch(/fill="#[0-9a-fA-F]{3,8}"/);

    applyTheme({ ...daylight, logomark: "shown" });
    expect(getComputedStyle(svg).visibility).not.toBe("hidden");
    expect(getComputedStyle(svg).display).not.toBe("none");

    applyTheme({ ...daylight, logomark: "hidden" });
    expect(getComputedStyle(svg).visibility).toBe("hidden");
    expect(getComputedStyle(svg).display).not.toBe("none");
  });
});
