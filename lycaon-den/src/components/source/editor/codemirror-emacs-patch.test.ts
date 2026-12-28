import { readFileSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";

const denRoot = join(import.meta.dirname, "..", "..", "..", "..");
const patchPath = "patches/@replit+codemirror-emacs@6.1.0-registration-side-effects.patch";

describe("CodeMirror Emacs patch", () => {
  it("declares the patched dependency entry for the bundled Emacs keymap", () => {
    const packageJson = JSON.parse(
      readFileSync(join(denRoot, "package.json"), "utf8"),
    ) as { patchedDependencies?: Record<string, string> };
    expect(packageJson.patchedDependencies?.["@replit/codemirror-emacs@6.1.0"]).toBe(patchPath);
  });
});
