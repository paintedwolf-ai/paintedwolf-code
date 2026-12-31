// @vitest-environment jsdom
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { build } from "vite";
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

  it("retains Emacs keybindings and commands through a minified production bundle", async () => {
    const cacheRoot = join(denRoot, "node_modules", ".cache");
    mkdirSync(cacheRoot, { recursive: true });
    const workDir = mkdtempSync(join(cacheRoot, "den-emacs-bundle-"));
    const outDir = join(workDir, "dist");
    const entryFile = join(workDir, "entry.ts");
    // Mirror the app's ESM import in editor-editing-style.ts.
    writeFileSync(entryFile, 'export { EmacsHandler } from "@replit/codemirror-emacs";\n');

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
            entry: entryFile,
            formats: ["es"],
            fileName: () => "emacs-bundle.mjs",
          },
          rollupOptions: {
            external: ["@codemirror/state", "@codemirror/view", "@codemirror/commands"],
          },
        },
      });

      const bundlePath = join(outDir, "emacs-bundle.mjs");
      const bundled = (await import(pathToFileURL(bundlePath).href)) as {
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

      // Ctrl+F moves caret forward 1 char (proving EmacsHandler.bindKey survived optimization).
      const ctrlF = new KeyboardEvent("keydown", { key: "f", code: "KeyF", ctrlKey: true, cancelable: true });
      expect(Boolean(handler.handleKeyboard(ctrlF))).toBe(true);
      expect(view.state.selection.main.head).toBe(1);

      // Ctrl+D deletes the character under the caret ("alpha beta" -> "apha beta").
      const ctrlD = new KeyboardEvent("keydown", { key: "d", code: "KeyD", ctrlKey: true, cancelable: true });
      expect(Boolean(handler.handleKeyboard(ctrlD))).toBe(true);
      expect(view.state.doc.toString()).toBe("apha beta\ngamma");

      // Ctrl+B moves caret back to offset 0.
      const ctrlB = new KeyboardEvent("keydown", { key: "b", code: "KeyB", ctrlKey: true, cancelable: true });
      expect(Boolean(handler.handleKeyboard(ctrlB))).toBe(true);
      expect(view.state.selection.main.head).toBe(0);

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
