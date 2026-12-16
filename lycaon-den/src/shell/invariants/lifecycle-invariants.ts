import * as ts from "typescript";
import { readSourceText } from "../../test/stylesheet-source.ts";
import { join } from "node:path";
import { expect } from "vitest";
import {
  collectIdentifiers,
  findCallExpressions,
  findJsxElements,
  findJsxSubtreesWithAttr,
  findPropertyAssignments,
} from "../test/ast-helpers.ts";
import {
  denSrc,
  denTypeScriptFile,
  shellSource,
  type InvariantEntry,
} from "./common.ts";

function assertBoot01(): void {
  const boot = readSourceText(join(denSrc, "platform/connection/app-boot.ts"));
  expect(boot).toMatch(/lastActiveProjectId/);
  expect(boot).toMatch(/restoreLastActiveProject/);
}

function assertOpen01(): void {
  const shell = shellSource();
  expect(shell).toMatch(/ready\.mounted/);
  expect(shell).toMatch(/ready\.open/);
  expect(shell).toMatch(/<WorkspaceOpeningVeil\s+visible=\{!workspaceRevealed\(\)\}(?:\s|>)/);
  // The rail's workspace regions paint on the reveal frame.
  expect(shell).toMatch(/sessionsLoaded=\{sidebarChatsPublished\(\)\}/);
  expect(shell).toMatch(/const sidebarChatsPublished = \(\) =>\s*workspaceRevealed\(\) &&/);
  expect(shell).toMatch(/statusRevealed=\{workspaceRevealed\(\)\}/);
  const nav = readSourceText(join(denSrc, "components/nav/FocusedProjectNav.tsx"));
  expect(nav).toMatch(/data-presentation=\{props\.statusRevealed === false \? "preparing" : "published"\}/);
  // The session board and its git read are part of the open.
  for (const file of ["platform/connection/app-boot.ts", "components/shell/session-creation.ts"]) {
    const ast = denTypeScriptFile(file).ast;
    const afterEnrichProps = findPropertyAssignments(ast, "afterEnrich");
    expect(afterEnrichProps.length).toBeGreaterThan(0);
    const hasSessionBoardRun = afterEnrichProps.some((prop) =>
      findCallExpressions(prop.initializer, "run").some((call) => {
        const firstArg = call.arguments[0];
        if (!firstArg || !ts.isStringLiteral(firstArg) || firstArg.text !== "session-board") {
          return false;
        }
        return (
          ts.isPropertyAccessExpression(call.expression) &&
          ts.isCallExpression(call.expression.expression) &&
          ts.isIdentifier(call.expression.expression.expression) &&
          call.expression.expression.expression.text === "workspacePreparation"
        );
      }),
    );
    expect(hasSessionBoardRun, `${file}: afterEnrich must run session-board preparation`).toBe(
      true,
    );
  }
  const rail = readSourceText(join(denSrc, "components/nav/ChatTabRail.tsx"));
  expect(rail).toMatch(/usePresentationParticipant\(\s*"git-status"/);
  const columnsAst = denTypeScriptFile("components/shell/ShellColumns.tsx").ast;
  const stageTrees = findJsxSubtreesWithAttr(columnsAst, "aria-label", "Stage");
  expect(stageTrees.length).toBeGreaterThan(0);
  for (const stageTree of stageTrees) {
    expect(findJsxElements(stageTree, "ProjectLoadingStage")).toHaveLength(0);
  }

  const veil = readSourceText(
    join(denSrc, "components/shell/WorkspaceOpeningVeil.tsx"),
  );
  expect(veil).toMatch(/den-shell-workspace-veil/);

  const files = readSourceText(join(denSrc, "files/components/ProjectFilesView.tsx"));
  expect(files).toMatch(/createFilesWorkspacePresentation\(/);
  const presentation = readSourceText(join(denSrc, "files/components/files-workspace-presentation.ts"));
  expect(presentation).toMatch(/name: "files-stage"/);
  expect(shell).toMatch(/workspacePreparation\(projectId\)\.ready\(\)/);
}

function assertFilesChat01(): void {
  const view = readSourceText(join(denSrc, "files/components/ProjectFilesView.tsx"));
  // Chat changes invalidate workspace resolution, not file acquisition.
  expect(view).toMatch(/const sourceSessionId = \(\) => untrack\(chatSessionId\);/);
  expect(view).toMatch(/createFilesWorkspace\(\{[^}]*chatSessionId/);
  expect(view).toMatch(/<FilesNavigationPane[\s\S]*?sessionId=\{filesSourceAddress\(\)\}/);
  const navigation = readSourceText(join(denSrc, "files/components/FilesNavigationPane.tsx"));
  expect(navigation).toMatch(/<FilesTree[\s\S]*?sessionId=\{props\.sessionId\}/);
  // A prop taking the untracked read would freeze on the chat that mounted the stage.
  expect(view).not.toMatch(/=\{sourceSessionId\(\)\}/);
  const workspaceFile = denTypeScriptFile("files/source/files-workspace.ts");
  // Workspace identity is independent of the selected chat.
  const scopeKeyProps = findPropertyAssignments(workspaceFile.ast, "scopeKey");
  expect(scopeKeyProps.length).toBeGreaterThan(0);
  for (const prop of scopeKeyProps) {
    const identifiers = [...collectIdentifiers(prop.initializer)];
    expect(identifiers.filter((id) => /session|chat/i.test(id))).toEqual([]);
  }
  expect(workspaceFile.text).toMatch(/const address = workspace\.session_scoped \? sessionId : undefined;/);
}

function assertView01(): void {
  const subject = readSourceText(join(denSrc, "platform/windows/window-subject.ts"));
  const registry = readSourceText(join(denSrc, "platform/windows/workspace-view-registry.ts"));
  const host = readSourceText(join(denSrc, "../src-tauri/src/windows/item_windows.rs"));
  expect(subject).toMatch(/WindowSubject[\s\S]*viewId: string/);
  expect(registry).toMatch(/setCurrentWorkspaceContexts/);
  expect(host).toMatch(/Window \{view_id\}/);
}

function assertView02(): void {
  const items = readSourceText(join(denSrc, "../src-tauri/src/windows/item_windows.rs"));
  const lifecycle = readSourceText(join(denSrc, "../src-tauri/src/windows/workspace_lifecycle.rs"));
  expect(items).toMatch(/close_item_window/);
  expect(lifecycle).toMatch(/CloseRequested[\s\S]*main\.hide\(\)/);
}

export const BOOT_OPEN_INVARIANTS: InvariantEntry[] = [
  {
    id: "INV-BOOT-01",
    class: "required",
    structural: assertBoot01,
    note: "lastActiveProjectId wired in boot restore",
  },
  {
    id: "INV-OPEN-01",
    class: "required",
    structural: assertOpen01,
    note: "Workspace preparation is scoped to its project and reveals once its regions report content; rail chips and chat list paint on that frame",
  },
];

export const VIEW_FILES_INVARIANTS: InvariantEntry[] = [
  {
    id: "INV-FILES-01",
    class: "required",
    structural: assertFilesChat01,
    note: "Files addresses a chat, never keys on it; only a session-scoped workspace names one",
  },
  {
    id: "INV-VIEW-01",
    class: "required",
    structural: assertView01,
    note: "Peer views keep an immutable subject and host-assigned window slot",
  },
  {
    id: "INV-VIEW-02",
    class: "required",
    structural: assertView02,
    note: "Peer close is scoped; macOS main close hides instead of quitting",
  },
];
