import * as ts from "typescript";
import { expect } from "vitest";
import { FILE_BUFFER_KINDS } from "../../files/documents/project-files-buffer-kind.ts";
import { filesPaneKey, parseFilesPaneKey } from "../../files/components/files-pane-key.ts";
import { FOCUS_REGION_IDS } from "../../../shared/shell-vocabulary.generated.ts";
import {
  calleeName,
  collectIdentifiers,
  findCallExpressions,
  findJsxElements,
  getJsxAttribute,
  jsxAttrExpression,
} from "../test/ast-helpers.ts";
import {
  denTypeScriptFile,
  shellCorpus,
  type InvariantEntry,
} from "./common.ts";

function hasStringArgCall(root: ts.Node, fnName: string, expectedArg: string): boolean {
  return findCallExpressions(root, fnName).some((call) => {
    const arg = call.arguments[0];
    return arg !== undefined && ts.isStringLiteral(arg) && arg.text === expectedArg;
  });
}

function assertFocusKey01(): void {
  const shellFiles = shellCorpus();
  const shellIds = new Set<string>();
  for (const file of shellFiles) {
    for (const id of collectIdentifiers(file.ast)) shellIds.add(id);
  }
  for (const required of [
    "stabilizeActiveChat",
    "holdPresentedChat",
    "presentedChat",
    "readyChat",
    "railStatusProject",
    "railStatusSessionId",
  ]) {
    expect(shellIds.has(required), `shell missing ${required}`).toBe(true);
  }

  const keyedRailShow = shellFiles
    .flatMap((file) => findJsxElements(file.ast, "Show"))
    .some((el) => {
      const whenExpr = jsxAttrExpression(getJsxAttribute(el, "when"));
      const keyedAttr = getJsxAttribute(el, "keyed");
      return (
        keyedAttr !== undefined &&
        whenExpr !== undefined &&
        ts.isCallExpression(whenExpr) &&
        calleeName(whenExpr.expression) === "railStatusProject"
      );
    });
  expect(keyedRailShow).toBe(true);

  // Behavioral contract: pane keys are primitive strings round-tripping every buffer kind.
  for (const kind of FILE_BUFFER_KINDS) {
    const key = filesPaneKey("workspace/file.ts", kind);
    expect(typeof key).toBe("string");
    expect(parseFilesPaneKey(key)).toEqual({ key: "workspace/file.ts", kind });
  }

  // Resident deck mounts one pane per primitive pane key, wired through FilesPaneDeck -> SurfaceDeck.
  const filesAst = denTypeScriptFile("files/components/ProjectFilesView.tsx").ast;
  const presentationAst = denTypeScriptFile("files/components/files-workspace-presentation.ts").ast;
  const editorAst = denTypeScriptFile("files/components/FilesEditorWorkspace.tsx").ast;
  const deckAst = denTypeScriptFile("files/components/FilesPaneDeck.tsx").ast;

  expect(findCallExpressions(filesAst, "createFilesWorkspacePresentation").length).toBeGreaterThan(0);
  expect(findCallExpressions(presentationAst, "filesPaneKey").length).toBeGreaterThan(0);
  expect(findCallExpressions(deckAst, "parseFilesPaneKey").length).toBeGreaterThan(0);

  const editorDecks = findJsxElements(editorAst, "FilesPaneDeck");
  expect(
    editorDecks.some((el) => {
      const expr = jsxAttrExpression(getJsxAttribute(el, "activePane"));
      return expr !== undefined && calleeName(expr) === "props.activePane";
    }),
  ).toBe(true);

  const surfaceDecks = findJsxElements(deckAst, "SurfaceDeck");
  expect(
    surfaceDecks.some((el) => {
      const expr = jsxAttrExpression(getJsxAttribute(el, "active"));
      return expr !== undefined && calleeName(expr) === "props.activePane";
    }),
  ).toBe(true);

  const hostIds = collectIdentifiers(denTypeScriptFile("files/editor/files-editor-host.ts").ast);
  expect(hostIds.has("softDetachFilesEditor")).toBe(true);
  expect(hostIds.has("beginFilesEditorAttach")).toBe(true);
  expect(hostIds.has("SourceEditorHandlers")).toBe(true);

  // Behavioral + registration check for focus regions (Composer DOM bans are enforced by ESLint).
  expect(FOCUS_REGION_IDS).toContain("find");
  expect(FOCUS_REGION_IDS).toContain("settings");

  const composerAst = denTypeScriptFile("components/chatview/Composer.tsx").ast;
  expect(findCallExpressions(composerAst, "activeElementInFocusRegion").length).toBeGreaterThan(0);
  expect(hasStringArgCall(composerAst, "isFocusRegionMounted", "settings")).toBe(true);
  expect(hasStringArgCall(composerAst, "isFocusRegionMounted", "find")).toBe(true);

  const findBarAst = denTypeScriptFile("find/FindBar.tsx").ast;
  expect(hasStringArgCall(findBarAst, "registerFocusRegion", "find")).toBe(true);

  const settingsAst = denTypeScriptFile("components/settings/SettingsStagePanel.tsx").ast;
  expect(hasStringArgCall(settingsAst, "registerFocusRegion", "settings")).toBe(true);
}

export const FOCUS_INVARIANTS: InvariantEntry[] = [
  {
    id: "INV-FOCUS-KEY-01",
    class: "required",
    structural: assertFocusKey01,
    note: "Focus hosts use primitive/stabilized keyed Show identities; Files controls EditorView via host; composer respects focus regions",
  },
];
