import { describe, expect, it } from "vitest";
import { denStylesheetRules, parseStylesheet, stylesheetRules } from "../test/style-contracts/parsed-stylesheets.ts";
import { splitTopLevel } from "../test/style-contracts/stylesheet-parser.ts";
import { VITEST_REPOSITORY_SCAN_TIMEOUT_MS } from "../test/vitest-timeouts.ts";

const STATE = String.raw`\[open\]|\[data-animating\]|\[data-expanded="true"\]`;
const stateful = new RegExp(STATE);
const statefulShell = new RegExp(String.raw`(?:&|\.[a-zA-Z][\w-]*)(?:${STATE})\s*$`);
const frame = /den-chat-stream-frame|\[data-den-scrollport(?:[~|^$*]?=[^\]]*)?\]|\.den-scrollport(?!\w)/;
const paddingProperty =
  /^padding(?:-(?:top|bottom|left|right|inline(?:-start|-end)?|block(?:-start|-end)?))?$/;
const shellPaint = /^(?:background|border)(?:-[a-z-]+)?$/;

function selectorSubject(selector: string): string {
  let parenDepth = 0;
  let bracketDepth = 0;
  let quote: '"' | "'" | null = null;
  let lastCombinator = -1;
  const trimmed = selector.trim();
  for (let i = 0; i < trimmed.length; i++) {
    const ch = trimmed[i]!;
    if (quote) {
      if (ch === "\\" && i + 1 < trimmed.length) {
        i++;
      } else if (ch === quote) {
        quote = null;
      }
      continue;
    }
    if (ch === '"' || ch === "'") {
      quote = ch;
    } else if (ch === "(") {
      parenDepth++;
    } else if (ch === ")") {
      parenDepth = Math.max(0, parenDepth - 1);
    } else if (ch === "[") {
      bracketDepth++;
    } else if (ch === "]") {
      bracketDepth = Math.max(0, bracketDepth - 1);
    } else if (parenDepth === 0 && bracketDepth === 0 && /[\s>+~]/.test(ch)) {
      lastCombinator = i;
    }
  }
  return trimmed.slice(lastCombinator + 1);
}

type Rule = ReturnType<typeof stylesheetRules>[number];

function disclosurePaintViolations(rules: readonly Rule[]): string[] {
  return rules
    .filter((rule) =>
      splitTopLevel(rule.selector, /,/).some((selector) => statefulShell.test(selector)) &&
      rule.declarations.some(({ prop }) => shellPaint.test(prop)),
    )
    .map(({ location, selector }) => `${location}: ${selector}`);
}

function scrollportFramePaddingViolations(rules: readonly Rule[]): string[] {
  return rules.flatMap(({ selector, declarations, location }) => {
    if (!splitTopLevel(selector, /,/).some((part) => frame.test(selectorSubject(part)))) return [];
    return declarations
      .filter(({ prop, value }) => paddingProperty.test(prop) && !/^(?:0|0px|none)$/.test(value))
      .map(({ prop, value }) => `${location}: ${selector} declares ${prop}: ${value}`);
  });
}

describe("scrollport and disclosure style contracts", { timeout: VITEST_REPOSITORY_SCAN_TIMEOUT_MS }, () => {
  const rules = denStylesheetRules();

  it("keeps disclosure corners and shadows independent of open state", () => {
    const violations = rules.filter((rule) =>
      stateful.test(rule.selector) && rule.declarations.some(({ prop }) =>
        prop === "border-radius" || prop === "box-shadow",
      ),
    );
    expect(violations.map(({ location, selector }) => `${location}: ${selector}`)).toEqual([]);
  });

  it("keeps disclosure shell paint independent of open state", () => {
    expect(disclosurePaintViolations(rules)).toEqual([]);
  });

  it("keeps scrollport frame padding on the content extent", () => {
    expect(scrollportFramePaddingViolations(rules)).toEqual([]);
  });
});

it("detects logical padding, ancestor-qualified frames, and background longhands while allowing content children", () => {
  const rel = "fixture-contracts.css";
  const rules = stylesheetRules({
    rel,
    path: rel,
    text: `
.den-scrollport { padding-inline: 8px; }
.den-shell > .den-scrollport { padding-block-start: 4px; }
.den-scrollport > .den-scrollport__content { padding: 8px; padding-inline: 12px; }
.den-scrollport .child { padding-left: 6px; }
.card {
  &[open] { background-color: var(--den-surface); }
  &[open] > .body { background-color: var(--den-surface); }
}
`,
  });
  expect(scrollportFramePaddingViolations(rules)).toEqual([
    "fixture-contracts.css:2: .den-scrollport declares padding-inline: 8px",
    "fixture-contracts.css:3: .den-shell > .den-scrollport declares padding-block-start: 4px",
  ]);
  expect(disclosurePaintViolations(rules)).toEqual([
    "fixture-contracts.css:7: &[open]",
  ]);
});

it("reads only actual declarations from each nested rule", () => {
  const rel = "fixture.css";
  const file = {
    rel,
    path: rel,
    text: `@layer shell {
  .den-scrollport {
    /* padding: 10px; */
    --label: "border-radius: 5px";
    &[open] { border-radius: 5px; }
  }
}`,
  };
  expect(parseStylesheet(file)).toBe(parseStylesheet(file));
  expect(stylesheetRules(file)).toEqual([
    { selector: ".den-scrollport", location: "fixture.css:2", declarations: [{ prop: "--label", value: '"border-radius: 5px"' }] },
    { selector: "&[open]", location: "fixture.css:5", declarations: [{ prop: "border-radius", value: "5px" }] },
  ]);
});
