// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { probeFontAvailability } from "./font-availability.ts";

/** Supplies measured widths for the canvas probe. */
function stubCanvas(widths: (font: string) => number): void {
  const context = {
    font: "",
    measureText() {
      return { width: widths(context.font) };
    },
  };
  vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockReturnValue(
    context as unknown as CanvasRenderingContext2D,
  );
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe("probeFontAvailability", () => {
  it("reports a family that changes the measurement as available", () => {
    stubCanvas((font) => (font.includes("Berkeley Mono") ? 420 : 400));
    expect(probeFontAvailability("Berkeley Mono")).toBe("available");
  });

  it("reports a family that measures exactly like every sentinel as missing", () => {
    stubCanvas(() => 400);
    expect(probeFontAvailability("Fira Code")).toBe("unavailable");
  });

  it("does not call a family missing on one sentinel collision", () => {
    stubCanvas((font) => {
      if (font.includes("serif") && font.includes("Twin")) return 512;
      return 400;
    });
    expect(probeFontAvailability("Twin")).toBe("available");
  });

  it("says unknown when it cannot measure", () => {
    vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockReturnValue(null);
    expect(probeFontAvailability("Inter")).toBe("unknown");
  });

  it("says unknown when the sentinel itself measures nothing", () => {
    stubCanvas(() => 0);
    expect(probeFontAvailability("Inter")).toBe("unknown");
  });

  it("says unknown for an empty name", () => {
    stubCanvas(() => 400);
    expect(probeFontAvailability("   ")).toBe("unknown");
  });

  it("escapes a quote rather than breaking the font shorthand", () => {
    const seen: string[] = [];
    stubCanvas((font) => {
      seen.push(font);
      return 400;
    });
    probeFontAvailability('Ba"d');
    expect(seen.some((font) => font.includes('"Ba\\"d"'))).toBe(true);
  });

  it("escapes backslashes, quotes, and control characters for CSS font-family round-trip", () => {
    const seen: string[] = [];
    stubCanvas((font) => {
      seen.push(font);
      return 400;
    });

    const unescapeCssString = (literal: string): string => {
      expect(literal.startsWith('"') && literal.endsWith('"')).toBe(true);
      const inner = literal.slice(1, -1);
      let out = "";
      for (let i = 0; i < inner.length; i += 1) {
        const ch = inner[i];
        if (ch !== "\\") {
          out += ch;
          continue;
        }
        const rest = inner.slice(i + 1);
        const hex = /^([0-9a-f]{1,6}) ?/i.exec(rest);
        if (hex?.[1]) {
          out += String.fromCodePoint(Number.parseInt(hex[1], 16));
          i += hex[0].length;
        } else if (i + 1 < inner.length) {
          out += inner[i + 1];
          i += 1;
        }
      }
      return out;
    };

    const hasControlChar = (value: string): boolean => {
      for (let i = 0; i < value.length; i += 1) {
        const code = value.charCodeAt(i);
        if (code <= 0x1f || code === 0x7f) return true;
      }
      return false;
    };

    const tricky = 'Foo\\"Bar\\Baz\n\r\f\u0007\u007fEnd';
    probeFontAvailability(tricky);
    const candidate = seen.find((font) => font.startsWith('72px "'));
    expect(candidate).toBeDefined();
    expect(hasControlChar(candidate!)).toBe(false);
    const quotedLiteral = candidate!.slice("72px ".length, candidate!.lastIndexOf(", "));
    expect(quotedLiteral).toBe('"Foo\\\\\\"Bar\\\\Baz\\a \\d \\c \\7 \\7f End"');
    expect(unescapeCssString(quotedLiteral)).toBe(tricky);

    seen.length = 0;
    probeFontAvailability("Null\u0000Byte");
    const nulCandidate = seen.find((font) => font.startsWith('72px "'));
    expect(nulCandidate).toBeDefined();
    expect(nulCandidate).not.toContain("\u0000");
    const nulLiteral = nulCandidate!.slice("72px ".length, nulCandidate!.lastIndexOf(", "));
    expect(unescapeCssString(nulLiteral)).toBe("Null\uFFFDByte");
  });
});
