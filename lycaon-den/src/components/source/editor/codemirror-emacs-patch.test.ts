// @vitest-environment jsdom
import { mkdirSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import { createRequire } from "node:module";
import { join } from "node:path";
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { build } from "vite";
import { describe, expect, it } from "vitest";

const denRoot = join(import.meta.dirname, "..", "..", "..", "..");
const patchPath = "patches/@replit+codemirror-emacs@6.1.0-registration-side-effects.patch";
const denRequire = createRequire(join(denRoot, "package.json"));

describe("CodeMirror Emacs patch", () => {
  it("declares the patched dependency entry for the bundled Emacs keymap", () => {
    const packageJson = JSON.parse(
      readFileSync(join(denRoot, "package.json"), "utf8"),
    ) as { patchedDependencies?: Record<string, string> };
    expect(packageJson.patchedDependencies?.["@replit/codemirror-emacs@6.1.0"]).toBe(patchPath);
  });

  it("retains Emacs keybindings and commands through a minified production bundle", async () => {
    const cacheRoot = join(denRoot, "node_modules", ".cache");
    mkdirSync(cacheRoot, { recursive: true });
    const workDir = mkdtempSync(join(cacheRoot, "den-emacs-bundle-"));
    const outDir = join(workDir, "dist");
    const emacsEntry = denRequire.resolve("@replit/codemirror-emacs");

    const host = document.createElement("div");
    document.body.appendChild(host);
    let view: EditorView | undefined;
    try {
      await build({
        root: denRoot,
        configFile: false,
        logLevel: "silent",
        build: {
          outDir,
          emptyOutDir: true,
          minify: true,
          lib: {
            entry: emacsEntry,
            formats: ["cjs"],
            fileName: () => "emacs-bundle.cjs",
          },
          rollupOptions: {
            external: ["@codemirror/state", "@codemirror/view", "@codemirror/commands"],
          },
        },
      });

      const bundlePath = join(outDir, "emacs-bundle.cjs");
      const bundled = denRequire(bundlePath) as {
        EmacsHandler: new (view: EditorView) => {
          $emacsMark: unknown;
          setEmacsMark(pos: number | null): void;
          handleKeyboard(event: KeyboardEvent): unknown;
        };
      };

      view = new EditorView({
        state: EditorState.create({
          doc: "alpha beta\ngamma",
          selection: { anchor: 0 },
        }),
        parent: host,
      });
      const handler = new bundled.EmacsHandler(view);

      // Ctrl+E moves caret to end of the first line (proving EmacsHandler.bindKey survived optimization).
      const ctrlE = new KeyboardEvent("keydown", { key: "e", code: "KeyE", ctrlKey: true, cancelable: true });
      expect(Boolean(handler.handleKeyboard(ctrlE))).toBe(true);
      expect(view.state.selection.main.head).toBe(10);

      // Ctrl+A moves back to line start, then Ctrl+K kills to end of line.
      const ctrlA = new KeyboardEvent("keydown", { key: "a", code: "KeyA", ctrlKey: true, cancelable: true });
      expect(Boolean(handler.handleKeyboard(ctrlA))).toBe(true);
      expect(view.state.selection.main.head).toBe(0);

      const ctrlK = new KeyboardEvent("keydown", { key: "k", code: "KeyK", ctrlKey: true, cancelable: true });
      expect(Boolean(handler.handleKeyboard(ctrlK))).toBe(true);
      expect(view.state.doc.toString()).toBe("\ngamma");

      // Esc invokes unsetTransientMark (proving EmacsHandler.addCommands survived optimization).
      handler.setEmacsMark(0);
      expect(handler.$emacsMark).not.toBeNull();
      const esc = new KeyboardEvent("keydown", { key: "Escape", code: "Escape", cancelable: true });
      handler.handleKeyboard(esc);
      expect(handler.$emacsMark).toBeNull();
    } finally {
      view?.destroy();
      host.remove();
      rmSync(workDir, { recursive: true, force: true });
    }
  }, 30_000);
});
