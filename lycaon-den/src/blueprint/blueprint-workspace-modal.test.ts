import { afterEach, describe, expect, it } from "vitest";
import {
  blueprintIsTitleOnly,
  blueprintPreviewSource,
  markBlueprintWorkspaceOffered,
  blueprintWorkspaceOffered,
  blueprintWorkspaceOfferKey,
  resetBlueprintWorkspaceOffersForTests,
  revealInvisibleBlueprintChars,
} from "./blueprint-workspace-modal.ts";

afterEach(() => {
  resetBlueprintWorkspaceOffersForTests();
});

describe("blueprint workspace offers", () => {
  it("puts the workspace up once per ask", () => {
    const key = blueprintWorkspaceOfferKey("run-1", "2026-08-10T00:00:00Z");
    expect(blueprintWorkspaceOffered(key)).toBe(false);
    markBlueprintWorkspaceOffered(key);
    expect(blueprintWorkspaceOffered(key)).toBe(true);
  });

  // A revised blueprint is a new ask.
  it("treats a new revision, and a new run, as new asks", () => {
    const first = blueprintWorkspaceOfferKey("run-1", "2026-08-10T00:00:00Z");
    markBlueprintWorkspaceOffered(first);
    expect(
      blueprintWorkspaceOffered(blueprintWorkspaceOfferKey("run-1", "2026-08-10T01:00:00Z")),
    ).toBe(false);
    expect(
      blueprintWorkspaceOffered(blueprintWorkspaceOfferKey("run-2", "2026-08-10T00:00:00Z")),
    ).toBe(false);
  });

  it("keys a run with no revision stamp yet", () => {
    expect(blueprintWorkspaceOfferKey("run-1")).toBe("run-1:0");
    expect(blueprintWorkspaceOfferKey("run-1", "  ")).toBe("run-1:0");
  });
});

describe("blueprintPreviewSource", () => {
  it("renders leading frontmatter as a fenced code block instead of stripping it", () => {
    expect(
      blueprintPreviewSource("---\nstatus: draft\n---\n## Goal\n\nShip it\n"),
    ).toBe("```yaml\n---\nstatus: draft\n---\n```\n\n## Goal\n\nShip it\n");
  });

  it("renders an empty leading frontmatter block as a code block", () => {
    expect(blueprintPreviewSource("---\n---\n## Goal\n\nShip it\n")).toBe(
      "```yaml\n---\n---\n```\n\n## Goal\n\nShip it\n",
    );
    expect(blueprintPreviewSource("---\r\n---\r\n## Goal\r\n")).toBe(
      "```yaml\n---\r\n---\n```\n\n## Goal\r\n",
    );
    expect(blueprintPreviewSource("---\n---")).toBe("```yaml\n---\n---\n```");
    expect(blueprintIsTitleOnly("---\n---\n# Ship it\n")).toBe(true);
    expect(
      blueprintPreviewSource("---\n---\n## Goal\n\n---\n\nAfter divider\n"),
    ).toBe("```yaml\n---\n---\n```\n\n## Goal\n\n---\n\nAfter divider\n");
    expect(
      blueprintPreviewSource("---\r\n---\r\n## Goal\r\n\r\n---\r\n\r\nAfter\r\n"),
    ).toBe("```yaml\n---\r\n---\n```\n\n## Goal\r\n\r\n---\r\n\r\nAfter\r\n");
    expect(
      blueprintIsTitleOnly("---\n---\n# Ship it\n\n---\n", "Ship it"),
    ).toBe(false);
  });

  it("uses a longer fence when frontmatter contains backticks", () => {
    expect(
      blueprintPreviewSource("---\nnote: ```hidden```\n---\nBody\n"),
    ).toBe("````yaml\n---\nnote: ```hidden```\n---\n````\n\nBody\n");
  });

  it("leaves a body with no frontmatter alone", () => {
    expect(blueprintPreviewSource("## Goal\n\nShip it\n")).toBe(
      "## Goal\n\nShip it\n",
    );
  });

  it("leaves invisible chars intact before parsing and reveals them via revealInvisibleBlueprintChars", () => {
    expect(blueprintPreviewSource("\u200B: keep-as-text")).toBe(
      "\u200B: keep-as-text",
    );
    expect(revealInvisibleBlueprintChars("safe\u200Bname\u202Ertl")).toBe(
      "safe[U+200B]name[U+202E]rtl",
    );
    expect(revealInvisibleBlueprintChars("می\u200Cخواهم 👨‍👩‍👧‍👦")).toBe(
      "می\u200Cخواهم 👨‍👩‍👧‍👦",
    );
  });
});

describe("blueprintIsTitleOnly", () => {
  // The card's title row already says everything a stub carries.
  it("recognizes a stub of title-only frontmatter and at most a matching title heading", () => {
    expect(blueprintIsTitleOnly("", "Ship it")).toBe(true);
    expect(blueprintIsTitleOnly("---\ntitle: Ship it\n---\n", "Ship it")).toBe(true);
    expect(
      blueprintIsTitleOnly("---\ntitle: Ship it\n---\n\n# Ship it\n\n", "Ship it"),
    ).toBe(true);
    expect(blueprintIsTitleOnly("# Ship it\n", "Ship it")).toBe(true);
  });

  it("treats a second title line, mismatched heading, non-title frontmatter, or body as content", () => {
    expect(
      blueprintIsTitleOnly(
        "---\ntitle: Ship it\ntitle: Hidden second title\n---\n",
        "Ship it",
      ),
    ).toBe(false);
    expect(
      blueprintIsTitleOnly("---\ntitle: Different title\n---\n", "Ship it"),
    ).toBe(false);
    expect(
      blueprintIsTitleOnly("# Different heading\n", "Ship it"),
    ).toBe(false);
    expect(
      blueprintIsTitleOnly("---\ntitle: Ship it\n---\n\n# Different heading\n", "Ship it"),
    ).toBe(false);
    expect(blueprintIsTitleOnly("---\ntitle: Ship it\nnote: extra\n---\n")).toBe(
      false,
    );
    expect(blueprintIsTitleOnly("---\ntitle: Ship it\n---\n## Goal\n")).toBe(
      false,
    );
    expect(blueprintIsTitleOnly("# Ship it\n\nShip it.\n")).toBe(false);
    expect(blueprintIsTitleOnly("## Goal\n\nShip it\n")).toBe(false);
  });
});
