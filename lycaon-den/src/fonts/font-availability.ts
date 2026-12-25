/** Availability of an unbundled font family. */
export type FontAvailability = "available" | "unavailable" | "unknown";

/** Multiple sentinels avoid a coincidental metric match. */
const SENTINELS = ["monospace", "serif", "sans-serif"] as const;

/** Mixed glyph widths distinguish most faces. */
const PROBE_TEXT = "mmmmmmmmmmlliWWWWWW0Oo1Il";

const PROBE_SIZE = "72px";

function probeContext(): CanvasRenderingContext2D | null {
  try {
    return document.createElement("canvas").getContext("2d");
  } catch {
    return null;
  }
}

function widthOf(context: CanvasRenderingContext2D, font: string): number {
  context.font = font;
  return context.measureText(PROBE_TEXT).width;
}

/** Serializes CSS string contents per CSSOM (quotes, backslashes, controls). */
function escapeCssString(value: string): string {
  let out = "";
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code === 0) {
      out += "\uFFFD";
    } else if ((code >= 0x01 && code <= 0x1f) || code === 0x7f) {
      out += `\\${code.toString(16)} `;
    } else if (code === 0x22 || code === 0x5c) {
      out += `\\${value[i]}`;
    } else {
      out += value[i];
    }
  }
  return out;
}

/** Compares glyph widths with fallback sentinels. */
export function probeFontAvailability(family: string): FontAvailability {
  const name = family.trim();
  if (!name) return "unknown";

  const context = probeContext();
  if (!context) return "unknown";

  const quoted = `"${escapeCssString(name)}"`;
  for (const sentinel of SENTINELS) {
    const baseline = widthOf(context, `${PROBE_SIZE} ${sentinel}`);
    const candidate = widthOf(context, `${PROBE_SIZE} ${quoted}, ${sentinel}`);
    if (baseline <= 0) return "unknown";
    if (candidate !== baseline) return "available";
  }
  return "unavailable";
}
