import * as ts from "typescript";
import { readSourceText } from "../../test/stylesheet-source.ts";
import { join } from "node:path";
import { expect, vi } from "vitest";
import {
  createSessionSwitchGeneration,
  runCreateSession,
  runResumeSession,
  type SessionSwitchDeps,
} from "../../chat/session/session-switch.ts";
import {
  calleeName,
  findCallExpressions,
  findFunction,
  findJsxElements,
  findJsxSubtreesWithAttr,
  findPropertyAssignments,
  getJsxAttribute,
  isBinaryComparison,
  jsxAttrExpression,
  unwrapArrowBodyExpression,
  visit,
} from "./ast-helpers.ts";
import {
  denSrc,
  denTypeScriptFile,
  shellCorpus,
  shellSource,
  type InvariantEntry,
} from "./common.ts";

function makeSwitchDeps(events: string[]): SessionSwitchDeps {
  return {
    returnToHome: vi.fn(() => events.push("returnToHome")),
    clearChatForSessionSwitch: vi.fn(() => events.push("clearChatForSessionSwitch")),
    beginSessionResumeSwitch: vi.fn(() => events.push("beginSessionResumeSwitch")),
    completeChatSessionHydration: vi.fn(() => events.push("completeChatSessionHydration")),
    resetChat: vi.fn(() => events.push("resetChat")),
    reportError: vi.fn(() => events.push("reportError")),
    openSession: vi.fn(() => events.push("openSession")),
    snapshotSessionChat: vi.fn(() => events.push("snapshotSessionChat")),
    restoreCachedSessionChat: vi.fn(() => {
      events.push("restoreCachedSessionChat");
      return false;
    }),
    prepareProject: vi.fn(async () => {
      events.push("prepareProject");
    }),
  };
}

async function assertNav04(): Promise<void> {
  const shellStore = readSourceText(join(denSrc, "store/shell-store.ts"));
  expect(shellStore).toMatch(/export type SwitchKind/);
  const src = readSourceText(join(denSrc, "chat/session/session-switch.ts"));
  expect(src).not.toMatch(/export type SwitchKind\s*=/);

  const events: string[] = [];
  const deps = makeSwitchDeps(events);
  await runResumeSession({
    generation: createSessionSwitchGeneration(),
    scope: { projectId: "proj-b", sessionId: "sess-b" },
    kind: "cross-project",
    deps,
    hasClient: true,
    hydrate: async () => {
      events.push("hydrate");
    },
  });
  const clearIdx = events.indexOf("clearChatForSessionSwitch");
  const prepareIdx = events.indexOf("prepareProject");
  expect(clearIdx).toBeGreaterThan(-1);
  expect(prepareIdx).toBeGreaterThan(clearIdx);
}

async function assertNav05(): Promise<void> {
  const crossEvents: string[] = [];
  const crossDeps = makeSwitchDeps(crossEvents);
  await runResumeSession({
    generation: createSessionSwitchGeneration(),
    scope: { projectId: "proj-b", sessionId: "sess-b" },
    kind: "cross-project",
    deps: crossDeps,
    hasClient: true,
    hydrate: async () => {},
  });
  expect(crossDeps.beginSessionResumeSwitch).not.toHaveBeenCalled();
  expect(crossDeps.restoreCachedSessionChat).not.toHaveBeenCalled();

  const sameEvents: string[] = [];
  const sameDeps = makeSwitchDeps(sameEvents);
  await runResumeSession({
    generation: createSessionSwitchGeneration(),
    scope: { projectId: "proj-a", sessionId: "sess-a2" },
    kind: "same-project",
    deps: sameDeps,
    hasClient: true,
    hydrate: async () => {},
  });
  expect(sameDeps.restoreCachedSessionChat).toHaveBeenCalled();
}

function assertNav06(): void {
  const shell = shellSource();
  expect(shell).toMatch(/deriveStageScope/);
  expect(shell).toMatch(/readyChat/);
  expect(shell).toMatch(/showChatTabRail/);
  expect(shell).toMatch(/useResidentStack/);
  expect(shell).toMatch(/ResidentSurface/);
  expect(shell).toMatch(/holdPresentedChat/);
  expect(shell).toMatch(/restoreCachedSessionChat/);
  const navigation = readSourceText(join(denSrc, "components/shell/session-navigation.ts"));
  expect(navigation).toMatch(/prepareProjectScope/);
  expect(readSourceText(join(denSrc, "platform/connection/app-boot.ts"))).toMatch(/prepareProjectScope/);
  expect(readSourceText(join(denSrc, "chat/session/prepare-project.ts"))).toMatch(
    /if \(alreadyLive\) return/,
  );
  expect(navigation).toMatch(
    /keepStage = opts\?\.keepStage \?\? options\.conversationInLayout\(\)/,
  );
  expect(shell).toMatch(/chatStack/);
  expect(shell).toMatch(/stageStack/);
  expect(shell).toMatch(/ChatTabChromeProvider/);
  expect(shell).toMatch(/const ChatStageBody/);
  expect(shell).toMatch(/export function ChatWorkspace/);
  expect(shell).toMatch(/export function WorkspaceStage/);

  const files = shellCorpus();
  const chatWorkspaceFile = denTypeScriptFile("components/shell/ChatWorkspace.tsx");
  const chatViews = findJsxElements(chatWorkspaceFile.ast, "ChatView");
  expect(chatViews.length).toBeGreaterThan(0);
  for (const chatView of chatViews) {
    const projectsExpr = jsxAttrExpression(getJsxAttribute(chatView, "projects"));
    expect(projectsExpr ? calleeName(projectsExpr) : null).toBe("props.projects");
    let parent: ts.Node | undefined = chatView.parent;
    while (parent) {
      if (ts.isJsxOpeningLikeElement(parent) && parent.tagName.getText() === "Show") {
        const whenExpr = jsxAttrExpression(getJsxAttribute(parent, "when"));
        expect(whenExpr ? findCallExpressions(whenExpr, "activeChat") : []).toHaveLength(0);
      }
      parent = parent.parent;
    }
  }

  // Each chat layer reads its own key's presence in the chat stack.
  const columnsFile = denTypeScriptFile("components/shell/ShellColumns.tsx");
  expect(columnsFile.text).toMatch(/props\.children\(chat, \(\) => props\.stack\.presence\(key\)\)/);
  expect(shell).toMatch(/<ShellChatColumn[\s\S]*stack=\{chatStack\}/);

  const chatWorkspaceElements = files.flatMap((file) => findJsxElements(file.ast, "ChatWorkspace"));
  expect(chatWorkspaceElements.length).toBeGreaterThan(0);
  const hasPresenceBoundWorkspace = chatWorkspaceElements.some((el) => {
    const pendingBody = unwrapArrowBodyExpression(jsxAttrExpression(getJsxAttribute(el, "pending")));
    const pendingLhs = isBinaryComparison(pendingBody, ts.SyntaxKind.EqualsEqualsEqualsToken, "pending");
    const activeBody = unwrapArrowBodyExpression(
      jsxAttrExpression(getJsxAttribute(el, "surfaceActive")),
    );
    const activeLhs = isBinaryComparison(activeBody, ts.SyntaxKind.ExclamationEqualsEqualsToken, "idle");
    return (
      pendingLhs !== null &&
      ts.isCallExpression(pendingLhs) &&
      calleeName(pendingLhs.expression) === "presence" &&
      activeLhs !== null &&
      ts.isCallExpression(activeLhs) &&
      calleeName(activeLhs.expression) === "presence"
    );
  });
  expect(hasPresenceBoundWorkspace).toBe(true);

  expect(shell).toMatch(/const chatColDual = \(\) => chatStack\.pending\(\) != null/);
  expect(shell).not.toMatch(/const chatColDual = \(\) =>\s*splitLive\(\) &&/);
  expect(shell).toMatch(/"den-stage-boot": layer\.pending\(\) === true/);

  const stageTrees = findJsxSubtreesWithAttr(columnsFile.ast, "aria-label", "Stage");
  expect(stageTrees.length).toBeGreaterThan(0);
  for (const stageTree of stageTrees) {
    expect(findJsxElements(stageTree, "ChatStage")).toHaveLength(0);
  }
}

async function assertNav07(): Promise<void> {
  const events: string[] = [];
  const deps = makeSwitchDeps(events);
  let resolveEnrich!: () => void;
  const enrichPending = new Promise<void>((resolve) => {
    resolveEnrich = resolve;
  });

  const result = await runCreateSession({
    generation: createSessionSwitchGeneration(),
    projectId: "proj-a",
    deps,
    hasClient: true,
    create: async () => {
      events.push("create");
      return { projectId: "proj-a", sessionId: "sess-new" };
    },
    enrich: async () => {
      events.push("enrich:start");
      await enrichPending;
      events.push("enrich:done");
    },
  });

  expect(result).not.toBeNull();
  expect(deps.completeChatSessionHydration).toHaveBeenCalledTimes(1);
  expect(events).not.toContain("enrich:done");

  resolveEnrich();
  await result!.enrichment;
  expect(events.indexOf("completeChatSessionHydration")).toBeLessThan(
    events.indexOf("enrich:done"),
  );
}

function assertNav08(): void {
  const lifecycleAst = denTypeScriptFile("chat/session/session-lifecycle.ts").ast;
  const enrichFn = findFunction(lifecycleAst, "enrichCreatedSession");
  expect(enrichFn).toBeDefined();
  expect(findCallExpressions(enrichFn!, "resumeProjectEventsAfter")).toHaveLength(0);

  // Session navigation builds the create flow from session-creation.ts.
  const navigation = readSourceText(join(denSrc, "components/shell/session-navigation.ts"));
  expect(navigation).toMatch(/const startEmptySession = createSessionCreation\(/);

  for (const rel of ["components/shell/session-creation.ts", "platform/connection/app-boot.ts"]) {
    const ast = denTypeScriptFile(rel).ast;
    const createCalls = findCallExpressions(ast, "runCreateSession");
    expect(createCalls.length, `${rel}: expected runCreateSession call`).toBeGreaterThan(0);
    const enrichProps = createCalls.flatMap((call) => findPropertyAssignments(call, "enrich"));
    expect(enrichProps.length, `${rel}: expected enrich option`).toBeGreaterThan(0);
    for (const prop of enrichProps) {
      expect(findCallExpressions(prop.initializer, "enrichCreatedSession").length).toBeGreaterThan(0);
      expect(findCallExpressions(prop.initializer, "resumeChatSession")).toHaveLength(0);
    }
  }
}

function assertNav09(): void {
  const navigation = readSourceText(join(denSrc, "components/shell/session-navigation.ts"));
  expect(navigation).toMatch(/const startEmptySession = createSessionCreation\(/);

  const creationAst = denTypeScriptFile("components/shell/session-creation.ts").ast;
  const startFn = findFunction(creationAst, "startEmptySession");
  expect(startFn).toBeDefined();

  const fenceCalls = findCallExpressions(startFn!, "shellSessionSwitchGeneration.next");
  const connectCalls = findCallExpressions(startFn!, "connectAppBackend");
  const createProjectCalls = findCallExpressions(startFn!, "activeClient.createProject");
  const upsertCalls = findCallExpressions(startFn!, "options.projects.upsert");

  expect(fenceCalls.length).toBeGreaterThan(0);
  expect(connectCalls.length).toBeGreaterThan(0);
  expect(createProjectCalls.length).toBeGreaterThan(0);
  expect(upsertCalls.length).toBeGreaterThan(0);

  expect(fenceCalls[0]!.getStart()).toBeLessThan(connectCalls[0]!.getStart());

  const createPos = createProjectCalls[0]!.getStart();
  const upsertPos = upsertCalls.find((call) => call.getStart() > createPos)?.getStart();
  expect(upsertPos).toBeDefined();

  let hasCurrentGuardBetween = false;
  visit(startFn!, (node) => {
    if (!ts.isIfStatement(node)) return;
    const pos = node.getStart();
    if (pos <= createPos || pos >= upsertPos!) return;
    if (findCallExpressions(node.expression, "creationIsCurrent").length > 0) {
      let returnsEarly = false;
      visit(node.thenStatement, (child) => {
        if (ts.isReturnStatement(child)) returnsEarly = true;
      });
      if (returnsEarly) hasCurrentGuardBetween = true;
    }
  });
  expect(hasCurrentGuardBetween).toBe(true);
}

function assertNav10(): void {
  const files = shellCorpus();
  const navElements = files.flatMap((file) => findJsxElements(file.ast, "FocusedProjectNav"));
  expect(navElements.length).toBeGreaterThan(0);
  for (const navEl of navElements) {
    const activeChatAttr = jsxAttrExpression(getJsxAttribute(navEl, "activeChat"));
    expect(
      activeChatAttr !== undefined &&
        ts.isCallExpression(activeChatAttr) &&
        calleeName(activeChatAttr.expression) === "activeChat",
    ).toBe(true);
  }

  const peerWindowsAst = denTypeScriptFile("components/shell/shell-peer-windows.ts").ast;
  const peerFn = findFunction(peerWindowsAst, "focusedPeerSubject");
  expect(peerFn).toBeDefined();
  expect(findCallExpressions(peerFn!, "activeChat").length).toBeGreaterThan(0);
  expect(findCallExpressions(peerFn!, "presentedChat")).toHaveLength(0);
}

export const NAV_INVARIANTS: InvariantEntry[] = [
  {
    id: "INV-NAV-01",
    class: "forbidden",
    pattern: "setActiveProject",
    roots: join(denSrc, "src"),
    note: "Switch-intent API only — beginStageSwitch / commitStageScope",
  },
  {
    id: "INV-NAV-02",
    class: "forbidden",
    pattern: "let activeProjectId",
    roots: join(denSrc, "src/platform/connection/app-connection.ts"),
    note: "The app connection is the active-project authority",
  },
  {
    id: "INV-NAV-03",
    class: "required",
    pattern: "deriveStageScope",
    roots: join(denSrc, "components/shell/shell-workspace-presentation.ts"),
    note: "Main stage reads deriveStageScope",
  },
  {
    id: "INV-NAV-04",
    class: "required",
    structural: assertNav04,
    note: "runResumeSession SwitchKind + clearChat before hydrate on cross-project",
  },
  {
    id: "INV-NAV-05",
    class: "forbidden",
    structural: assertNav05,
    note: "Cross-project path must not call beginSessionResumeSwitch or restoreCachedSessionChat",
  },
  {
    id: "INV-NAV-07",
    class: "required",
    structural: assertNav07,
    note: "runCreateSession unlocks before deferred enrich (no await enrich/hydrate)",
  },
  {
    id: "INV-NAV-08",
    class: "required",
    structural: assertNav08,
    note: "Create enrich uses enrichCreatedSession (no resumeProjectEventsAfter / resumeChatSession)",
  },
  {
    id: "INV-NAV-09",
    class: "required",
    structural: assertNav09,
    note: "Session creation is fenced before backend work and stale results stay out of local state",
  },
  {
    id: "INV-NAV-10",
    class: "required",
    structural: assertNav10,
    note: "Sidebar selection and the peer-window subject follow the selected chat, not the painted one",
  },
  {
    id: "INV-NAV-06",
    class: "required",
    structural: assertNav06,
    note: "ChatView renders under ChatTabChromeProvider in the resident chat stack",
  },
];
