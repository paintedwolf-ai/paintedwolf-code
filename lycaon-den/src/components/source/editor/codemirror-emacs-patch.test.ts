// @vitest-environment jsdom
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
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
    const workDir = mkdtempSync(join(tmpdir(), "den-emacs-bundle-"));
    const entryFile = join(workDir, "entry.js");
    const outDir = join(workDir, "dist");
    writeFileSync(
      entryFile,
      'export { EmacsHandler } from "@replit/codemirror-emacs";\n',
      "utf8",
    );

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

      const bundleUrl = `${pathToFileURL(join(outDir, "emacs-bundle.mjs")).href}?t=${Date.now()}`;
      const bundled = (await import(bundleUrl)) as {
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
