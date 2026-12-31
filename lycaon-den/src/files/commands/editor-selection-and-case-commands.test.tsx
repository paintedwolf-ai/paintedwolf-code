// @vitest-environment jsdom
import { createSignal, flush } from "solid-js";
import { cleanup, render } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { EditorSelection, EditorState } from "@codemirror/state";
import { EditorView, keymap } from "@codemirror/view";
import { buildEditorCommandBridge } from "../../components/source/editor/editor-command-bridge.ts";
import { EDITOR_MUTATION_COMMAND_IDS } from "../../components/source/editor/editor-commands.ts";
import { resetContributionStoreForTest } from "../../contributions/contribution-store.ts";
import { dispatchContributionCommand } from "../../contributions/dispatch.ts";
import { seedStockFrame } from "../../contributions/stock-frame-test.ts";
import {
  claimShortcutBoundary,
  invokeCommand,
  resetDispatcherForTests,
  setFilesStageActive,
} from "../../shortcuts/dispatcher.ts";
import { setShortcutPlatformForTests } from "../../shortcuts/platform.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import { clearFilesStoresForTests, projectFilesState } from "../documents/files-buffer-state.ts";
import { applyFilesBufferLoad } from "../documents/project-files-buffer-io.ts";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import {
  beginFilesEditorAttach,
  completeFilesEditorAttach,
  resetFilesEditorHostForTests,
} from "../editor/files-editor-host.ts";
import { bindFilesCommands } from "./files-command-bindings.ts";

const PROJECT = "p-editor-cmd";
const DOC_TEXT = "alpha beta\nalpha gamma\n";

type BufferMode = "writable" | "readonly" | "worker";

function mountEditorFixture(mode: BufferMode, initialDoc = DOC_TEXT, selection = EditorSelection.single(0)) {
  const replaceProjectSource = vi.fn();
  const performSave = vi.fn(async () => true);
  const client = stubClient({ replaceProjectSource });
  const isWorker = mode === "worker";
  const isReadOnly = mode !== "writable";
  const path = isWorker ? "src/worker-view.ts" : mode === "readonly" ? "src/readonly.ts" : "src/editable.ts";
  const openedKey = openFilesBuffer(PROJECT, {
    rootId: "r1",
    rootLabel: "app",
    path,
    intent: "permanent",
    ...(isWorker ? { workspaceKey: "ws-worker", workerLabel: "Worker A" } : {}),
  });
  applyFilesBufferLoad(PROJECT, openedKey, {
    file_id: `f-${mode}`,
    version_id: `v-${mode}`,
    workspace_id: isWorker ? "ws-worker" : "ws-project",
    workspace_kind: isWorker ? "worker" : "project",
    path,
    content: initialDoc,
    writable: !isReadOnly,
    size_bytes: initialDoc.length,
    sha256: `sha-${mode}`,
    over_limit: false,
    binary: false,
  });
  const key = projectFilesState(PROJECT).activeKey!;
  const [activeKey, setActiveKey] = createSignal<string | null>(key);

  const host = document.createElement("div");
  document.body.appendChild(host);
  const plan = beginFilesEditorAttach({
    projectId: PROJECT,
    key,
    path,
    draft: initialDoc,
    host,
  });
  const docChangeSpy = vi.fn();
  const view = new EditorView({
    state: EditorState.create({
      doc: initialDoc,
      selection,
      extensions: [
        EditorState.allowMultipleSelections.of(true),
        ...(isReadOnly ? [EditorState.readOnly.of(true), EditorView.editable.of(false)] : []),
        buildEditorCommandBridge("macos", null),
        EditorView.updateListener.of((update) => {
          if (update.docChanged) docChangeSpy(update.state.doc.toString());
        }),
      ],
    }),
    parent: host,
  });
  completeFilesEditorAttach({
    projectId: PROJECT,
    key,
    path,
    view,
    handlers: plan.handlers,
    host,
  });

  function Probe() {
    bindFilesCommands({
      scope: {
        projectId: () => PROJECT,
        client: () => client,
        sourceSessionId: () => "sess-1",
        state: () => projectFilesState(PROJECT),
        activeBuffer: () => {
          const k = activeKey();
          return k ? (projectFilesState(PROJECT).byKey[k] ?? null) : null;
        },
        aimedKey: () => activeKey(),
        versionForBuffer: () => null,
        setSaveError: vi.fn(),
      },
      appStore: createAppStore(),
      tree: () => undefined,
      createTargetDir: () => null,
      showFilesTree: vi.fn(),
      toggleFilesTree: vi.fn(),
      treeReveal: { unavailable: () => null },
      revealInTree: vi.fn(),
      editorPaneEl: () => host,
      readerHandles: new Map(),
      tabs: {
        moveTab: vi.fn(),
        cycleTab: vi.fn(),
        restoreJumpEntry: vi.fn(),
        openFilesList: vi.fn(),
        reopenClosedTab: vi.fn(),
      },
      requestCloseTab: vi.fn(),
      documents: { performSave, toggleLineEndings: vi.fn() },
      versions: { returnToCurrent: vi.fn(), stepVersion: vi.fn() },
      restoration: {
        runSelectedVersionRestore: vi.fn(async () => undefined),
        runFileRevert: vi.fn(async () => undefined),
        runEditorHunkReject: vi.fn(async () => undefined),
      },
      editorActions: {
        handoffSelectionToChat: vi.fn(),
        secretScreenReport: () => "",
        openMarkSecretDialog: vi.fn(),
        buildEditorActionContext: () => null,
        abortEditorAction: vi.fn(),
      },
      runSourceHistory: vi.fn(async () => undefined),
      runGoToDefinition: vi.fn(async () => undefined),
    });
    return null;
  }

  render(() => (
    <ResidentPresenceProvider presence="active">
      <Probe />
    </ResidentPresenceProvider>
  ));
  flush();

  const runBridgeKey = (cmKey: string): boolean => {
    const binding = view.state.facet(keymap).flat().find((entry) => entry.key === cmKey);
    expect(binding, `expected bridge binding for ${cmKey}`).toBeDefined();
    return binding!.run!(view);
  };

  return {
    key,
    view,
    host,
    docChangeSpy,
    replaceProjectSource,
    performSave,
    setActiveKey,
    runBridgeKey,
  };
}

beforeEach(() => {
  setShortcutPlatformForTests("macos");
  seedStockFrame();
  setFilesStageActive(true);
});

afterEach(() => {
  cleanup();
  resetFilesEditorHostForTests();
  clearFilesStoresForTests();
  resetDispatcherForTests();
  resetContributionStoreForTest();
  setShortcutPlatformForTests(null);
  document.body.innerHTML = "";
  vi.clearAllMocks();
});

describe("editor case transformation and Mod+D selection across buffer modes", () => {
  it("transforms selected text with Mod+Alt+U (upper) and Mod+Alt+L (lower) independent of frame reverse lookup", () => {
    const f = mountEditorFixture("writable", "hello World\n", EditorSelection.single(0, 5));

    // Explicit chord "Mod-Alt-u" must uppercase the selected word without looking up handler_id from the frame.
    expect(f.runBridgeKey("Mod-Alt-u")).toBe(true);
    expect(f.view.state.doc.toString()).toBe("HELLO World\n");
    expect(f.view.state.selection.main.from).toBe(0);
    expect(f.view.state.selection.main.to).toBe(5);

    // Explicit chord "Mod-Alt-l" must lowercase the selected word.
    expect(f.runBridgeKey("Mod-Alt-l")).toBe(true);
    expect(f.view.state.doc.toString()).toBe("hello World\n");
    expect(f.view.state.selection.main.from).toBe(0);
    expect(f.view.state.selection.main.to).toBe(5);

    // Select "World" and verify mixed-case round-trip.
    f.view.dispatch({ selection: EditorSelection.single(6, 11) });
    expect(f.runBridgeKey("Mod-Alt-u")).toBe(true);
    expect(f.view.state.doc.toString()).toBe("hello WORLD\n");
    expect(f.runBridgeKey("Mod-Alt-l")).toBe(true);
    expect(f.view.state.doc.toString()).toBe("hello world\n");
  });

  it("invokes upper and lower case transforms by their fixed contribution command IDs", async () => {
    const f = mountEditorFixture("writable", "hello World\n", EditorSelection.single(0, 5));
    const deps = { client: null, projectId: PROJECT, sessionId: null };

    const upperFirst = await dispatchContributionCommand(
      "painted-wolf/platform:editor-to-upper-case",
      deps,
    );
    expect(upperFirst.ok).toBe(true);
    expect(f.view.state.doc.toString()).toBe("HELLO World\n");

    const lowerFirst = await dispatchContributionCommand(
      "painted-wolf/platform:editor-to-lower-case",
      deps,
    );
    expect(lowerFirst.ok).toBe(true);
    expect(f.view.state.doc.toString()).toBe("hello World\n");

    f.view.dispatch({ selection: EditorSelection.single(6, 11) });
    const upperSecond = await dispatchContributionCommand(
      "painted-wolf/platform:editor-to-upper-case",
      deps,
    );
    expect(upperSecond.ok).toBe(true);
    expect(f.view.state.doc.toString()).toBe("hello WORLD\n");

    const lowerSecond = await dispatchContributionCommand(
      "painted-wolf/platform:editor-to-lower-case",
      deps,
    );
    expect(lowerSecond.ok).toBe(true);
    expect(f.view.state.doc.toString()).toBe("hello world\n");
  });

  it.each<BufferMode>(["writable", "readonly", "worker"])(
    "allows Mod+D multi-occurrence selection in %s buffers with unchanged document and no writes",
    (mode) => {
      const f = mountEditorFixture(mode, DOC_TEXT, EditorSelection.single(1));

      // First Mod+D selects the word under the cursor ("alpha").
      expect(f.runBridgeKey("Mod-d")).toBe(true);
      expect(f.view.state.selection.ranges.map((r) => [r.from, r.to])).toEqual([[0, 5]]);
      expect(f.view.state.doc.toString()).toBe(DOC_TEXT);

      // Second Mod+D adds the next occurrence of "alpha" on line 2.
      expect(f.runBridgeKey("Mod-d")).toBe(true);
      expect(f.view.state.selection.ranges.map((r) => [r.from, r.to])).toEqual([
        [0, 5],
        [11, 16],
      ]);
      expect(f.view.state.doc.toString()).toBe(DOC_TEXT);
      expect(f.docChangeSpy).not.toHaveBeenCalled();
      expect(f.replaceProjectSource).not.toHaveBeenCalled();
      expect(f.performSave).not.toHaveBeenCalled();
    },
  );

  it.each<BufferMode>(["readonly", "worker"])(
    "refuses all 5 document-mutating editor commands in %s buffers with unchanged document and no writes",
    (mode) => {
      const f = mountEditorFixture(mode, "beta\nalpha\n", EditorSelection.single(0, 10));

      for (const id of EDITOR_MUTATION_COMMAND_IDS) {
        expect(invokeCommand(id)).toBe("ran");
      }
      expect(f.runBridgeKey("Mod-Alt-u")).toBe(true);
      expect(f.runBridgeKey("Mod-Alt-l")).toBe(true);

      expect(f.view.state.doc.toString()).toBe("beta\nalpha\n");
      expect(f.docChangeSpy).not.toHaveBeenCalled();
      expect(f.replaceProjectSource).not.toHaveBeenCalled();
      expect(f.performSave).not.toHaveBeenCalled();
    },
  );

  it("retains files_stage_active, modal shortcut boundary, and active editor guards", () => {
    const f = mountEditorFixture("readonly", DOC_TEXT, EditorSelection.single(1));

    // When files stage is inactive, Mod+D does not run.
    setFilesStageActive(false);
    expect(f.runBridgeKey("Mod-d")).toBe(false);
    expect(f.view.state.selection.ranges.map((r) => [r.from, r.to])).toEqual([[1, 1]]);

    // When a modal shortcut boundary is active, Mod+D does not run even with files stage active.
    setFilesStageActive(true);
    const releaseModal = claimShortcutBoundary();
    expect(f.runBridgeKey("Mod-d")).toBe(false);
    expect(f.view.state.selection.ranges.map((r) => [r.from, r.to])).toEqual([[1, 1]]);
    releaseModal();

    // When no active buffer is targeted, editor commands are no-ops and do not alter selection.
    f.setActiveKey(null);
    flush();
    expect(f.runBridgeKey("Mod-d")).toBe(true);
    expect(f.view.state.selection.ranges.map((r) => [r.from, r.to])).toEqual([[1, 1]]);

    // Restoring active buffer resumes Mod+D selection cleanly.
    f.setActiveKey(f.key);
    flush();
    expect(f.runBridgeKey("Mod-d")).toBe(true);
    expect(f.view.state.selection.ranges.map((r) => [r.from, r.to])).toEqual([[0, 5]]);
    expect(f.view.state.doc.toString()).toBe(DOC_TEXT);
  });
});
