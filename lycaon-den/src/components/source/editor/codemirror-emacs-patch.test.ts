// @vitest-environment jsdom
import { mkdirSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import { createRequire } from "node:module";
import { join } from "node:path";
import type { EditorState as EditorStateType } from "@codemirror/state";
import type { EditorView as EditorViewType } from "@codemirror/view";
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
    let view: EditorViewType | undefined;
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

      const { EditorState } = denRequire("@codemirror/state") as { EditorState: typeof EditorStateType };
      const { EditorView } = denRequire("@codemirror/view") as { EditorView: typeof EditorViewType };
      const bundlePath = join(outDir, "emacs-bundle.cjs");
      const bundled = denRequire(bundlePath) as {
        EmacsHandler: new (view: EditorViewType) => {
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
