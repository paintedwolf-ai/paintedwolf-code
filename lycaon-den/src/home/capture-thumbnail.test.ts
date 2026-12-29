// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from "vitest";
import { recordProjectThumbnail } from "./thumbnail-store.ts";
import {
  captureProjectThumbnail,
  renderProjectThumbnail,
} from "./capture-thumbnail.ts";

vi.mock("../chat/stream/den-main-thread-perf.ts", () => ({
  perfMark: vi.fn(),
}));

vi.mock("../settings/appearance/appearance-prefs.ts", () => ({
  activeThemePaintKey: () => "theme-key",
}));

vi.mock("./thumbnail-store.ts", () => ({
  recordProjectThumbnail: vi.fn(),
}));

const palette = {
  background: "#111",
  panel: "#222",
  line: "#333",
  text: "#eee",
  muted: "#999",
  accent: "#58f",
};

beforeEach(() => {
  vi.mocked(recordProjectThumbnail).mockClear();
});

describe("renderProjectThumbnail", () => {
  it("renders a bounded semantic SVG from project state", () => {
    const domReads = vi.spyOn(window, "getComputedStyle");
    const dataUrl = renderProjectThumbnail(
      {
        projectName: "Painted & Wolf",
        sessionTitle: "Fix <performance>",
        messageCount: 42,
        stage: "Conversation",
      },
      palette,
    );

    const svg = decodeURIComponent(dataUrl.split(",", 2)[1] ?? "");
    expect(dataUrl).toMatch(/^data:image\/svg\+xml/);
    expect(svg).toContain("Painted &amp; Wolf");
    expect(svg).toContain("Fix &lt;performance&gt;");
    expect(svg).toContain("42 messages");
    const document = new DOMParser().parseFromString(svg, "image/svg+xml");
    const textClip = document.querySelector("clipPath#project-thumb-text rect");
    expect(textClip?.getAttribute("x")).toBe("108");
    expect(textClip?.getAttribute("width")).toBe("188");
    expect(document.querySelectorAll("text")).toHaveLength(3);
    for (const text of document.querySelectorAll("text")) {
      expect(text.parentElement?.getAttribute("clip-path")).toBe(
        "url(#project-thumb-text)",
      );
    }
    expect(document.querySelector("text:last-of-type")?.getAttribute("y")).toBe(
      "86",
    );
    expect(svg.length).toBeLessThan(3_500);
    expect(domReads).not.toHaveBeenCalled();
  });

  it("truncates valid non-BMP characters at code-point boundaries without breaking SVG encoding", () => {
    // Non-BMP emoji straddling each field's truncation boundary (34, 42, 20):
    // UTF-16 .slice(0, max - 1) would split the surrogate pair and throw URIError in encodeURIComponent.
    const dataUrl = renderProjectThumbnail(
      {
        projectName: `${"a".repeat(32)}🐺xy`,
        sessionTitle: `${"b".repeat(40)}🚀xy`,
        messageCount: 12,
        stage: `${"c".repeat(18)}🐺xy`,
      },
      palette,
    );

    const svg = decodeURIComponent(dataUrl.split(",", 2)[1] ?? "");
    const parsed = new DOMParser().parseFromString(svg, "image/svg+xml");
    const texts = Array.from(parsed.querySelectorAll("text"), (node) => node.textContent ?? "");
    expect(parsed.querySelector("parsererror")).toBeNull();
    expect(texts).toEqual([
      `${"a".repeat(32)}🐺…`,
      `${"c".repeat(18)}🐺… · 12 messages`,
      `${"b".repeat(40)}🚀…`,
    ]);

    // Neighboring boundary control: exact max code points with non-BMP character stays untruncated.
    const exactUrl = renderProjectThumbnail(
      {
        projectName: `${"a".repeat(33)}🐺`,
        sessionTitle: `${"b".repeat(41)}🚀`,
        messageCount: 3,
        stage: `${"c".repeat(19)}🐺`,
      },
      palette,
    );
    const exactSvg = decodeURIComponent(exactUrl.split(",", 2)[1] ?? "");
    const exactParsed = new DOMParser().parseFromString(exactSvg, "image/svg+xml");
    const exactTexts = Array.from(exactParsed.querySelectorAll("text"), (node) => node.textContent ?? "");
    expect(exactParsed.querySelector("parsererror")).toBeNull();
    expect(exactTexts).toEqual([
      `${"a".repeat(33)}🐺`,
      `${"c".repeat(19)}🐺 · 3 messages`,
      `${"b".repeat(41)}🚀`,
    ]);

    // Neighboring boundary control: non-BMP character starting right at max is dropped cleanly before ellipsis.
    const afterBoundaryUrl = renderProjectThumbnail(
      {
        projectName: `${"a".repeat(33)}🐺z`,
        sessionTitle: `${"b".repeat(41)}🚀z`,
        messageCount: 1,
        stage: `${"c".repeat(19)}🐺z`,
      },
      palette,
    );
    const afterBoundarySvg = decodeURIComponent(afterBoundaryUrl.split(",", 2)[1] ?? "");
    const afterParsed = new DOMParser().parseFromString(afterBoundarySvg, "image/svg+xml");
    const afterTexts = Array.from(afterParsed.querySelectorAll("text"), (node) => node.textContent ?? "");
    expect(afterParsed.querySelector("parsererror")).toBeNull();
    expect(afterTexts).toEqual([
      `${"a".repeat(33)}…`,
      `${"c".repeat(19)}… · 1 messages`,
      `${"b".repeat(41)}…`,
    ]);
  });
});

describe("captureProjectThumbnail", () => {
  it("stores the semantic thumbnail under the active paint key", () => {
    captureProjectThumbnail("p1", {
      projectName: "Painted Wolf",
      sessionTitle: "Performance",
      messageCount: 7,
      stage: "Conversation",
    });

    expect(recordProjectThumbnail).toHaveBeenCalledWith(
      "p1",
      expect.stringMatching(/^data:image\/svg\+xml/),
      "theme-key",
    );
  });
});
