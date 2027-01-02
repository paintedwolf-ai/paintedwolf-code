import * as ts from "typescript";
import { readSourceText } from "../../test/stylesheet-source.ts";
import { join } from "node:path";
import { expect, vi } from "vitest";
import {
  createSessionSwitchGeneration,
  runCreateSession,
  runResumeSession,
  shellSessionSwitchGeneration,
  type SessionSwitchDeps,
} from "../../chat/session/session-switch.ts";
import { createSessionCreation } from "../../components/shell/session-creation.ts";
import {
  bindCreatedSession,
  enrichCreatedSession,
} from "../../chat/session/session-lifecycle.ts";
import {
  bindAppConnection,
  disconnectAppBackend,
  setLycaonClientForTest,
  subscribeProjectEvents,
} from "../../platform/connection/app-connection.ts";
import { setBackendConnection } from "../../platform/connection/backend.ts";
import { createLycaonClient } from "../../api/client-impl.ts";
import { connectionServicesFixture } from "../../test/connection-services-fixture.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { stubClient } from "../../test/client-fixture.ts";
import {
  calleeName,
  collectIdentifiers,
  findCallExpressions,
  findFunction,
  findJsxElements,
  findJsxSubtreesWithAttr,
  findPropertyAssignments,
  getJsxAttribute,
  isBinaryComparison,
  jsxAttrExpression,
  unwrapArrowBodyExpression,
} from "../test/ast-helpers.ts";
import {
  denSrc,
  denTypeScriptFile,
  shellCorpus,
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

function activeChatShowAncestors(node: ts.Node): ts.CallExpression[] {
  const hits: ts.CallExpression[] = [];
  let parent: ts.Node | undefined = node.parent;
  while (parent) {
    if (ts.isJsxElement(parent) && parent.openingElement.tagName.getText() === "Show") {
      const whenExpr = jsxAttrExpression(getJsxAttribute(parent.openingElement, "when"));
      if (whenExpr) {
        hits.push(...findCallExpressions(whenExpr, "activeChat"));
      }
    }
    parent = parent.parent;
  }
  return hits;
}
function assertNav06(): void {
  // Verify the ancestor guard detects a synthetic <Show when={activeChat()}><ChatView /></Show>.
  const synthetic = ts.createSourceFile(
    "synthetic.tsx",
    `export const Bad = () => <Show when={activeChat()}><ChatView /></Show>;`,
    ts.ScriptTarget.Latest,
    true,
    ts.ScriptKind.TSX,
  );
  const syntheticChatViews = findJsxElements(synthetic, "ChatView");
  expect(syntheticChatViews).toHaveLength(1);
  expect(activeChatShowAncestors(syntheticChatViews[0]!)).toHaveLength(1);

  const files = shellCorpus();
  const shellIds = new Set<string>();
  for (const file of files) {
    for (const id of collectIdentifiers(file.ast)) shellIds.add(id);
  }
  for (const symbol of [
    "deriveStageScope",
    "readyChat",
    "showChatTabRail",
    "useResidentStack",
    "ResidentSurface",
    "holdPresentedChat",
    "restoreCachedSessionChat",
    "chatStack",
    "stageStack",
    "ChatTabChromeProvider",
    "ChatStageBody",
    "ChatWorkspace",
    "WorkspaceStage",
  ]) {
    expect(shellIds.has(symbol), `shell missing ${symbol}`).toBe(true);
  }

  expect(
    findCallExpressions(denTypeScriptFile("components/shell/session-navigation.ts").ast, "prepareProjectScope")
      .length,
  ).toBeGreaterThan(0);
  expect(
    findCallExpressions(denTypeScriptFile("platform/connection/app-boot.ts").ast, "prepareProjectScope")
      .length,
  ).toBeGreaterThan(0);

  const chatWorkspaceFile = denTypeScriptFile("components/shell/ChatWorkspace.tsx");
  const chatViews = findJsxElements(chatWorkspaceFile.ast, "ChatView");
  expect(chatViews.length).toBeGreaterThan(0);
  for (const chatView of chatViews) {
    const projectsExpr = jsxAttrExpression(getJsxAttribute(chatView, "projects"));
    expect(projectsExpr ? calleeName(projectsExpr) : null).toBe("props.projects");
    expect(activeChatShowAncestors(chatView)).toHaveLength(0);
  }

  // Each chat layer reads its own key's presence in the chat stack.
  const columnsFile = denTypeScriptFile("components/shell/ShellColumns.tsx");
  expect(findCallExpressions(columnsFile.ast, "props.stack.presence").length).toBeGreaterThan(0);
  expect(
    files
      .flatMap((file) => findJsxElements(file.ast, "ShellChatColumn"))
      .some((el) => {
        const stackExpr = jsxAttrExpression(getJsxAttribute(el, "stack"));
        return stackExpr !== undefined && ts.isIdentifier(stackExpr) && stackExpr.text === "chatStack";
      }),
  ).toBe(true);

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

  const chatColDualFn = files
    .map((file) => findFunction(file.ast, "chatColDual"))
    .find((fn) => fn !== undefined);
  expect(chatColDualFn).toBeDefined();
  expect(findCallExpressions(chatColDualFn!, "chatStack.pending").length).toBeGreaterThan(0);
  expect(findCallExpressions(chatColDualFn!, "splitLive")).toHaveLength(0);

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

async function assertNav08(): Promise<void> {
  // Session navigation builds the create flow from session-creation.ts.
  const navAst = denTypeScriptFile("components/shell/session-navigation.ts").ast;
  expect(findCallExpressions(navAst, "createSessionCreation").length).toBeGreaterThan(0);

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

  // Created-chat enrichment replays events after the bootstrap cursor so newer state arrives.
  const encoder = new TextEncoder();
  const appStore = createAppStore();
  const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "tok-nav08" };
  const session = {
    mode: "agent" as const,
    started: true,
    root_session_id: "sess-nav08",
    id: "sess-nav08",
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    project_id: "proj-nav08",
    posture: "build" as const,
    status: "idle" as const,
    workspace_path: "/tmp/nav08",
    created_at: "2026-12-26T00:00:00Z",
    activity_at: "2026-12-26T00:00:00Z",
    updated_at: "2026-12-26T00:00:00Z",
  };
  const afterCursorEvent = {
    v: 1,
    event_id: "evt-nav08-after",
    cursor: "cur-nav08-2",
    entity_revision: 2,
    topic: "session",
    published_at: "2026-12-26T00:00:02Z",
    scope: { kind: "session", project_id: "proj-nav08", session_id: "sess-nav08" },
    data: { id: "sess-nav08", project_id: "proj-nav08", action: "updated", status: "busy" },
  };
  const sseCursors: Array<string | null> = [];
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input));
    if (url.pathname === "/v1/events") {
      const after = url.searchParams.get("after");
      sseCursors.push(after);
      const stream = new ReadableStream<Uint8Array>({
        start(controller) {
          controller.enqueue(encoder.encode(": connected\n\n"));
          if (after === "cur-nav08-1") {
            controller.enqueue(encoder.encode(`data: ${JSON.stringify(afterCursorEvent)}\n\n`));
          }
          init?.signal?.addEventListener("abort", () => {
            try { controller.close(); } catch { /* closed */ }
          }, { once: true });
        },
      });
      return new Response(stream, { status: 200, headers: { "Content-Type": "text/event-stream" } });
    }
    if (url.pathname === "/v1/sessions/sess-nav08/bootstrap") {
      return new Response(JSON.stringify({
        event_cursor: "cur-nav08-1",
        session,
        transcript: { messages: [], watermark: 0, turn_clocks: {}, turn_loads: {} },
        progress: { steps: [], revision: 0 },
        turn_clock: { session_id: "sess-nav08", active_ms: 0, work_ms: 0, running: false },
        findings: { findings: [], revision: 0 },
        queue: { queue_items: [], hold: false, sending: false, revision: 0 },
        coordinator: {},
        background_outputs: [],
        previews: [],
        workers: [],
        checkpoints: [],
      }), { status: 200, headers: { "Content-Type": "application/json" } });
    }
    if (url.pathname === "/v1/sessions/sess-nav08/workflow-runs") {
      return new Response(JSON.stringify({ runs: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
    }
    if (url.pathname === "/v1/sessions/sess-nav08/workflow/active") {
      return new Response(JSON.stringify({ code: "not_found", message: "none" }), { status: 404 });
    }
    return new Response(JSON.stringify([]), { status: 200, headers: { "Content-Type": "application/json" } });
  }));
  const binding = bindAppConnection(connectionServicesFixture({ app: appStore }));
  setBackendConnection(conn);
  const client = createLycaonClient(conn);
  bindCreatedSession(appStore, session);
  subscribeProjectEvents(appStore, "proj-nav08");
  try {
    await enrichCreatedSession(appStore, client, "sess-nav08", [], { projectId: "proj-nav08" });
    await vi.waitFor(() => expect(sseCursors).toContain("cur-nav08-1"));
    await vi.waitFor(() => expect(appStore.state.currentSession?.status).toBe("busy"));
  } finally {
    disconnectAppBackend();
    binding.dispose();
    vi.unstubAllGlobals();
  }
}

async function assertNav09(): Promise<void> {
  const navAst = denTypeScriptFile("components/shell/session-navigation.ts").ast;
  expect(findCallExpressions(navAst, "createSessionCreation").length).toBeGreaterThan(0);

  // Superseded chat creation must not upsert the project, switch stage, or create a session.
  let resolveProject!: (project: { id: string; name: string; roots: never[] }) => void;
  const projectPending = new Promise<{ id: string; name: string; roots: never[] }>((resolve) => {
    resolveProject = resolve;
  });
  const createProject = vi.fn(() => projectPending);
  const createSession = vi.fn(async () => ({
    id: "sess-never",
    project_id: "proj-stale",
    status: "idle",
    workspace_path: "",
  }));
  const upsert = vi.fn();
  const shell = createShellStore("connected");
  const beginStageSwitchSpy = vi.spyOn(shell, "beginStageSwitch");
  const appStore = createAppStore();

  setLycaonClientForTest(stubClient({ createProject, createSession }) as never);
  try {
    const startEmptySession = createSessionCreation({
      shell,
      appStore,
      projects: { upsert, byId: () => undefined } as never,
      recents: { record: vi.fn() } as never,
      showProjects: vi.fn(),
      beginWorkspaceOpening: (label) => shell.beginWorkspaceOpening({ label }),
      conversationInLayout: () => true,
      sessionSwitchDeps: () => makeSwitchDeps([]),
    });

    const staleRun = startEmptySession({ kind: "new-project" });
    await vi.waitFor(() => expect(createProject).toHaveBeenCalledTimes(1));

    // Another navigation supersedes the in-flight creation before createProject resolves.
    shellSessionSwitchGeneration.next();
    resolveProject({ id: "proj-stale", name: "Stale", roots: [] });
    await staleRun;

    expect(upsert).not.toHaveBeenCalled();
    expect(beginStageSwitchSpy).not.toHaveBeenCalled();
    expect(createSession).not.toHaveBeenCalled();

    // Positive control: a non-superseded creation upserts the project and begins the stage switch.
    const liveProject = { id: "proj-live", name: "Live", roots: [] };
    const createLiveProject = vi.fn(async () => liveProject);
    const createLiveSession = vi.fn(async () => ({
      id: "sess-live",
      project_id: "proj-live",
      status: "idle",
      workspace_path: "",
    }));
    setLycaonClientForTest(stubClient({ createProject: createLiveProject, createSession: createLiveSession }) as never);

    await startEmptySession({ kind: "new-project" });
    expect(upsert).toHaveBeenCalledWith(liveProject);
    expect(beginStageSwitchSpy).toHaveBeenCalledWith({
      projectId: "proj-live",
      kind: "cross-project",
    });
    expect(createLiveSession).toHaveBeenCalledTimes(1);
  } finally {
    setLycaonClientForTest(null);
  }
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
  expect(findCallExpressions(peerFn!, "resolveFocusedSubject").length).toBeGreaterThan(0);
  const resolveFn = findFunction(peerWindowsAst, "resolveFocusedSubject");
  expect(resolveFn).toBeDefined();
  expect(findCallExpressions(resolveFn!, "activeChat").length).toBeGreaterThan(0);
  for (const fn of [peerFn!, resolveFn!]) {
    expect(findCallExpressions(fn, "presentedChat")).toHaveLength(0);
  }
}

export const NAV_INVARIANTS: InvariantEntry[] = [
  {
    id: "INV-NAV-01",
    class: "forbidden",
    pattern: "setActiveProject",
    roots: denSrc,
    note: "Switch-intent API only — beginStageSwitch / commitStageScope (also enforced by ESLint)",
  },
  {
    id: "INV-NAV-02",
    class: "forbidden",
    pattern: "let activeProjectId",
    roots: join(denSrc, "platform/connection/app-connection.ts"),
    note: "The app connection is the active-project authority (also enforced by ESLint)",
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
    note: "Create enrich uses enrichCreatedSession and replays live events after the bootstrap cursor",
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
