// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, describe, expect, it } from "vitest";
import type { ContributionTheme } from "../api/types.ts";
import {
  BOOT_THEME_STORAGE_KEY,
  clearBootPaletteForTests,
  rememberBootPalette,
} from "./boot-theme-cache.ts";

const indexHtml = readFileSync(
  join(dirname(fileURLToPath(import.meta.url)), "..", "..", "index.html"),
  "utf8",
);

/** The boot script lives inline in index.html and cannot be imported. */
type BootReplay = {
  /** The root the boot script stamped. */
  root: HTMLElement;
  /** The scheme-scoped rule it injected, or "" when it replayed nothing. */
  css: string;
};

function runBootReplay(options: {
  store: Record<string, string>;
  prefersDark: boolean;
}): BootReplay {
  const source = [...indexHtml.matchAll(/<script>([\s\S]*?)<\/script>/g)]
    .map((match) => match[1]!)
    .find((block) => block.includes(BOOT_THEME_STORAGE_KEY));
  expect(
    source,
    `no inline boot script in index.html reads ${BOOT_THEME_STORAGE_KEY}`,
  ).toBeTruthy();

  const root = document.createElement("div");
  const head = document.createElement("head");
  const fakeWindow = {
    matchMedia: (query: string) => ({
      matches: query.includes("dark") && options.prefersDark,
    }),
  };
  const fakeStorage = {
    getItem: (key: string) => options.store[key] ?? null,
  };
  // The production boot script is executable-only inline source.
  // eslint-disable-next-line @typescript-eslint/no-implied-eval
  new Function("window", "document", "localStorage", source!)(
    fakeWindow,
    {
      documentElement: root,
      head,
      createElement: (tag: string) => document.createElement(tag),
    },
    fakeStorage,
  );
  return { root, css: head.textContent ?? "" };
}

function theme(
  id: string,
  appearance: "light" | "dark",
  background: string,
): ContributionTheme {
  return {
    id,
    name: id,
    appearance,
    tokens: { background, text: "#000000" },
    syntax: {},
    icon_stroke: { weight: 1, cap: "round", join: "round" },
    window_colors: { main: "#a85830", anchors: ["#a85830", "#779933"], hue_spread: 24, chroma_min: 0.04, chroma_max: 0.16 },
    agent_colors: { main: "#6e7689", lightness_step: 0.1, chroma: 0.025 },
    logomark: "shown",
  };
}

function memo(): Record<string, string> {
  return { [BOOT_THEME_STORAGE_KEY]: localStorage.getItem(BOOT_THEME_STORAGE_KEY)! };
}

afterEach(() => clearBootPaletteForTests());

describe("boot theme memo", () => {
  it("replays the paint the last window painted", () => {
    rememberBootPalette("dark", {
      light: null,
      dark: theme("acme/kit:nightshade", "dark", "#0b0b10"),
    });

    const { root, css } = runBootReplay({ store: memo(), prefersDark: true });

    expect(root.getAttribute("data-den-appearance")).toBe("dark");
    expect(root.style.colorScheme).toBe("dark");
    expect(css).toContain("--den-background:#0b0b10");
  });

  it("paints the chosen mode, not the OS scheme", () => {
    rememberBootPalette("light", {
      light: theme("acme/kit:paper", "light", "#fdfcfb"),
      dark: null,
    });

    const { root, css } = runBootReplay({ store: memo(), prefersDark: true });

    expect(root.getAttribute("data-den-appearance")).toBe("light");
    expect(css).toContain("--den-background:#fdfcfb");
  });

  it("scopes the replay to the scheme it belongs to", () => {
    rememberBootPalette("light", {
      light: theme("acme/kit:paper", "light", "#fdfcfb"),
      dark: null,
    });

    const { css } = runBootReplay({ store: memo(), prefersDark: true });

    expect(css).toContain('[data-den-appearance="light"]');
    expect(css).not.toContain('[data-den-appearance="dark"]');
  });

  it("keeps both schemes, so `system` boots right whichever way the OS flipped", () => {
    rememberBootPalette("system", {
      light: theme("acme/kit:paper", "light", "#fdfcfb"),
      dark: theme("acme/kit:nightshade", "dark", "#0b0b10"),
    });

    const store = memo();
    expect(runBootReplay({ store, prefersDark: false }).css).toContain(
      "--den-background:#fdfcfb",
    );
    expect(runBootReplay({ store, prefersDark: true }).css).toContain(
      "--den-background:#0b0b10",
    );
  });

  it("stamps the scheme even with no paint for it yet", () => {
    rememberBootPalette("dark", { light: null, dark: null });

    const { root, css } = runBootReplay({ store: memo(), prefersDark: false });

    expect(root.getAttribute("data-den-appearance")).toBe("dark");
    expect(css).toBe("");
  });

  it("carries the logomark the theme quieted", () => {
    const quiet = theme("acme/kit:paper", "light", "#fdfcfb");
    quiet.logomark = "hidden";
    rememberBootPalette("light", { light: quiet, dark: null });

    const { root } = runBootReplay({ store: memo(), prefersDark: false });

    expect(root.getAttribute("data-den-logomark")).toBe("hidden");
  });

  it("replaces stale scheme paints with stock fallbacks", () => {
    rememberBootPalette("system", {
      light: theme("acme/kit:paper", "light", "#fdfcfb"),
      dark: theme("acme/kit:nightshade", "dark", "#0b0b10"),
    });
    rememberBootPalette("system", { light: null, dark: null });

    const store = memo();
    expect(runBootReplay({ store, prefersDark: false }).css).toBe("");
    expect(runBootReplay({ store, prefersDark: true }).css).toBe("");
  });

  it("falls through to the baked stylesheet on an unreadable memo", () => {
    const { root, css } = runBootReplay({
      store: { [BOOT_THEME_STORAGE_KEY]: "{not json" },
      prefersDark: true,
    });

    expect(root.getAttribute("data-den-appearance")).toBeNull();
    expect(css).toBe("");
  });
});

describe("boot fallback styles", () => {
  afterEach(() => {
    document.documentElement.removeAttribute("data-den-appearance");
    document.documentElement.style.colorScheme = "";
    document.querySelectorAll("style[data-boot-test]").forEach((el) => el.remove());
  });

  function mountInlineBootStyles(): HTMLStyleElement {
    const css = [...indexHtml.matchAll(/<style>([\s\S]*?)<\/style>/g)]
      .map((match) => match[1]!)
      .join("\n");
    const el = document.createElement("style");
    el.setAttribute("data-boot-test", "1");
    el.textContent = css;
    document.head.appendChild(el);
    return el;
  }

  function resolvedBackground(el: Element): string {
    const style = getComputedStyle(el);
    const raw = (style.backgroundColor || style.background).trim();
    const match = /^var\(\s*(--[\w-]+)\s*(?:,\s*(.+))?\)$/.exec(raw);
    if (!match) return raw;
    const custom =
      style.getPropertyValue(match[1]!).trim() ||
      getComputedStyle(document.documentElement).getPropertyValue(match[1]!).trim();
    return custom || (match[2]?.trim() ?? "");
  }

  it("prefers the memo's values over the stock literals when mounted with the boot stylesheet", () => {
    mountInlineBootStyles();
    const fallback = document.createElement("div");
    fallback.id = "den-boot-fallback";
    document.body.appendChild(fallback);
    const painted = [document.documentElement, document.body, fallback];

    try {
      // Dark stamped appearance falls back to stock dark when no memo rule is injected.
      document.documentElement.setAttribute("data-den-appearance", "dark");
      for (const el of painted) {
        expect(resolvedBackground(el)).toMatch(/^(?:#191817|rgb\(25,\s*24,\s*23\))$/);
      }

      // Light stamped appearance falls back to stock light.
      document.documentElement.setAttribute("data-den-appearance", "light");
      for (const el of painted) {
        expect(resolvedBackground(el)).toMatch(/^(?:#ffffff|rgb\(255,\s*255,\s*255\))$/);
      }

      // Replaying a memo stylesheet defines --den-background for the stamped scheme
      // and overrides the stock fallback across html, body, and the boot fallback overlay.
      rememberBootPalette("dark", {
        light: null,
        dark: theme("acme/kit:nightshade", "dark", "#0b0b10"),
      });
      const { root, css } = runBootReplay({ store: memo(), prefersDark: true });
      expect(root.getAttribute("data-den-appearance")).toBe("dark");
      const replayStyle = document.createElement("style");
      replayStyle.setAttribute("data-boot-test", "1");
      replayStyle.textContent = css;
      document.head.appendChild(replayStyle);

      document.documentElement.setAttribute("data-den-appearance", "dark");
      expect(getComputedStyle(document.documentElement).getPropertyValue("--den-background").trim()).toBe("#0b0b10");
      for (const el of painted) {
        expect(resolvedBackground(el)).toMatch(/^(?:#0b0b10|rgb\(11,\s*11,\s*16\))$/);
      }

      // The dark memo rule must not leak onto the light appearance.
      document.documentElement.setAttribute("data-den-appearance", "light");
      expect(getComputedStyle(document.documentElement).getPropertyValue("--den-background").trim()).toBe("");
      for (const el of painted) {
        expect(resolvedBackground(el)).toMatch(/^(?:#ffffff|rgb\(255,\s*255,\s*255\))$/);
      }
    } finally {
      fallback.remove();
    }
  });
});
