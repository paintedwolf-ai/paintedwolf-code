// @vitest-environment jsdom
import { createComponent } from "solid-js";
import { cleanup, render } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { SourceComparison, SourceComparisonSelector, SourceFileVersion } from "../../api/types.ts";
import { sourceReaderAccess } from "../../api/source-reader.ts";
import { invokeCommand, resetDispatcherForTests } from "../../shortcuts/dispatcher.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { sourceReaderFixture } from "../../test/source-reader-fixture.ts";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import { bindFilesCommands } from "../commands/files-command-bindings.ts";
import { fileBufferKey } from "../components/project-files-model.ts";
import { projectFilesState, type FileBuffer } from "../documents/files-buffer-state.ts";
import { resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
import { resetSourceComparisonCacheForTests } from "../source/source-comparison-cache.ts";
import { emptyFileVersionHistory, type FileVersionHistory, type FileVersionView } from "./file-version.ts";
import {
  resetFileVersionSelectionForTests,
  selectedVersionComparison,
  toggleVersionComparison,
} from "./files-version-selection.ts";
import { createVersionNavigation } from "./version-navigation.ts";

const PROJECT = "p1";
const SESSION = "sess-nav";
const KEY = fileBufferKey("r1", "src/main.ts", undefined, "f1");
const BUFFER = {
  key: KEY,
  rootId: "r1",
  rootLabel: "repo",
  fileId: "f1",
  path: "src/main.ts",
  name: "main.ts",
  kind: "text",
  loading: false,
  dirty: false,
  writable: true,
} as FileBuffer;

function version(
  id: string,
  overrides: Partial<SourceFileVersion> = {},
): SourceFileVersion {
  return {
    id,
    file_id: "f1",
    workspace_kind: "project",
    root_id: "r1",
    path: "src/main.ts",
    op: "write",
    state: "content",
    content_sha256: `sha-${id}`,
    size_bytes: 10,
    capture_state: "stored",
    capture_quality: "exact",
    landing: "working_file",
    ordinal: 1,
    turn: 0,
    created_at: "2026-09-01T10:00:00Z",
    ...overrides,
  };
}

const v1 = version("v1", { ordinal: 1, created_at: "2026-09-01T10:00:00Z", origin: "user" });
const v2 = version("v2", { ordinal: 2, created_at: "2026-09-02T10:00:00Z", origin: "agent", effect_id: "eff-v2" });
const v3 = version("v3", { ordinal: 3, created_at: "2026-09-03T10:00:00Z", origin: "user" });

const HISTORY: FileVersionHistory = {
  ...emptyFileVersionHistory(),
  status: "ready",
  gitStatus: "ready",
  versions: [v3, v2, v1], // newest to oldest
};

const COMPARISONS: Record<string, { before: string; after: string; sha256: string }> = {
  v1: { before: "", after: "export const rev = 1;\n", sha256: "sha-after-v1" },
  "eff-v2": { before: "export const rev = 1;\n", after: "export const rev = 2;\n", sha256: "sha-after-v2" },
  v3: { before: "export const rev = 2;\n", after: "export const rev = 3;\n", sha256: "sha-after-v3" },
};

function comparisonFor(key: string): SourceComparison {
  const entry = COMPARISONS[key];
  if (!entry) throw new Error(`Unexpected comparison key: ${key}`);
  return {
    in_range: true,
    location_changed: false,
    truncated: false,
    before: {
      state: "content",
      path: "src/main.ts",
      size_bytes: entry.before.length,
      availability: entry.before.length ? "available" : "absent",
      content: entry.before,
      sha256: `sha-before-${key}`,
    },
    after: {
      state: "content",
      path: "src/main.ts",
      size_bytes: entry.after.length,
      availability: "available",
      content: entry.after,
      sha256: entry.sha256,
    },
  };
}

type RecordedRequest = {
  project: string;
  source: SourceComparisonSelector;
  sessionId?: string;
};

function mountVersionBindings(
  resolveComparison?: (req: RecordedRequest) => Promise<SourceComparison>,
) {
  const requests: RecordedRequest[] = [];
  const reader = sourceReaderFixture(async (project, source, sessionId) => {
    const req: RecordedRequest = { project, source, sessionId };
    requests.push(req);
    if (resolveComparison) return resolveComparison(req);
    if (source.kind === "version") return comparisonFor(source.version_id);
    if (source.kind === "effect") return comparisonFor(source.effect_id);
    throw new Error(`Unexpected selector kind: ${source.kind}`);
  });
  const client = stubClient(reader.methods);
  const nav = createVersionNavigation({
    projectId: () => PROJECT,
    client: () => client,
    sourceSessionId: () => SESSION,
    walking: () => false,
    forgetVersionHistory: () => {},
    versionHistoryForBuffer: () => HISTORY,
  });

  function Probe() {
    bindFilesCommands({
      scope: {
        projectId: () => PROJECT,
        client: () => client,
        sourceSessionId: () => SESSION,
        state: () => projectFilesState(PROJECT),
        activeBuffer: () => BUFFER,
        aimedKey: () => KEY,
        versionForBuffer: nav.versionForBuffer,
        setSaveError: vi.fn(),
      },
      appStore: createAppStore(),
      tree: () => undefined,
      createTargetDir: () => null,
      showFilesTree: vi.fn(),
      toggleFilesTree: vi.fn(),
      treeReveal: { unavailable: () => null },
      revealInTree: vi.fn(),
      editorPaneEl: () => undefined,
      readerHandles: new Map(),
      tabs: {
        moveTab: vi.fn(),
        cycleTab: vi.fn(),
        restoreJumpEntry: vi.fn(),
        openFilesList: vi.fn(),
        reopenClosedTab: vi.fn(),
      },
      requestCloseTab: vi.fn(),
      documents: { performSave: vi.fn(async () => true), toggleLineEndings: vi.fn() },
      versions: { returnToCurrent: nav.returnToCurrent, stepVersion: nav.stepVersion },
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

  render(() =>
    createComponent(ResidentPresenceProvider, {
      presence: "active",
      get children() {
        return createComponent(Probe, {});
      },
    }),
  );

  return { client, nav, requests };
}

afterEach(() => {
  cleanup();
  resetDispatcherForTests();
  resetFileVersionSelectionForTests();
  resetSourceComparisonCacheForTests();
  resetProjectFilesForTests();
  vi.clearAllMocks();
});

describe("version navigation", () => {
  it("steps older through distinct versions via files.previousVersion and stops at the oldest boundary", async () => {
    const { client, nav, requests } = mountVersionBindings();

    expect(nav.versionForBuffer(BUFFER)).toBeNull();

    // Current -> v3 (newest historical version)
    expect(invokeCommand("files.previousVersion")).toBe("ran");
    await vi.waitFor(() => expect(nav.versionForBuffer(BUFFER)?.versionId).toBe("v3"));
    expect(requests).toEqual([
      { project: PROJECT, source: { kind: "version", version_id: "v3" }, sessionId: SESSION },
    ]);
    const view3 = nav.versionForBuffer(BUFFER)!;
    expect(view3.sha256).toBe("sha-after-v3");
    expect(view3.source.kind).toBe("reader");
    if (view3.source.kind === "reader") {
      expect(await sourceReaderAccess(client, PROJECT, view3.source.reader).content("after")).toBe(
        "export const rev = 3;\n",
      );
    }

    // v3 -> v2 (uses effect_id selector when recorded on the version)
    expect(invokeCommand("files.previousVersion")).toBe("ran");
    await vi.waitFor(() => expect(nav.versionForBuffer(BUFFER)?.versionId).toBe("v2"));
    expect(requests).toHaveLength(2);
    expect(requests[1]).toEqual({
      project: PROJECT,
      source: { kind: "effect", effect_id: "eff-v2" },
      sessionId: SESSION,
    });
    expect(nav.versionForBuffer(BUFFER)?.sha256).toBe("sha-after-v2");

    // v2 -> v1 (oldest historical version)
    expect(invokeCommand("files.previousVersion")).toBe("ran");
    await vi.waitFor(() => expect(nav.versionForBuffer(BUFFER)?.versionId).toBe("v1"));
    expect(requests).toHaveLength(3);
    expect(requests[2]).toEqual({
      project: PROJECT,
      source: { kind: "version", version_id: "v1" },
      sessionId: SESSION,
    });
    expect(nav.versionForBuffer(BUFFER)?.sha256).toBe("sha-after-v1");

    // Oldest boundary: stepping older from v1 keeps v1 selected and issues no extra request.
    expect(invokeCommand("files.previousVersion")).toBe("ran");
    await Promise.resolve();
    expect(nav.versionForBuffer(BUFFER)?.versionId).toBe("v1");
    expect(requests).toHaveLength(3);
  });

  it("steps newer through distinct versions via files.nextVersion, returns to Current, and stops at Current", async () => {
    const { nav, requests } = mountVersionBindings();

    // Start at Current: files.nextVersion is a boundary no-op with no comparison request.
    expect(nav.versionForBuffer(BUFFER)).toBeNull();
    expect(invokeCommand("files.nextVersion")).toBe("ran");
    await Promise.resolve();
    expect(nav.versionForBuffer(BUFFER)).toBeNull();
    expect(requests).toHaveLength(0);

    // Load v1 through the real comparison client as the starting historical position.
    nav.selectStoredVersion(v1);
    await vi.waitFor(() => expect(nav.versionForBuffer(BUFFER)?.versionId).toBe("v1"));
    expect(requests).toEqual([
      { project: PROJECT, source: { kind: "version", version_id: "v1" }, sessionId: SESSION },
    ]);

    // v1 -> v2
    expect(invokeCommand("files.nextVersion")).toBe("ran");
    await vi.waitFor(() => expect(nav.versionForBuffer(BUFFER)?.versionId).toBe("v2"));
    expect(requests[1]).toEqual({
      project: PROJECT,
      source: { kind: "effect", effect_id: "eff-v2" },
      sessionId: SESSION,
    });
    expect(nav.versionForBuffer(BUFFER)?.sha256).toBe("sha-after-v2");

    // v2 -> v3
    expect(invokeCommand("files.nextVersion")).toBe("ran");
    await vi.waitFor(() => expect(nav.versionForBuffer(BUFFER)?.versionId).toBe("v3"));
    expect(requests[2]).toEqual({
      project: PROJECT,
      source: { kind: "version", version_id: "v3" },
      sessionId: SESSION,
    });
    expect(nav.versionForBuffer(BUFFER)?.sha256).toBe("sha-after-v3");

    // v3 (index 0) -> Current via files.nextVersion without issuing a comparison request.
    expect(invokeCommand("files.nextVersion")).toBe("ran");
    expect(nav.versionForBuffer(BUFFER)).toBeNull();
    expect(requests).toHaveLength(3);

    // At Current boundary again: another files.nextVersion stays on Current.
    expect(invokeCommand("files.nextVersion")).toBe("ran");
    await Promise.resolve();
    expect(nav.versionForBuffer(BUFFER)).toBeNull();
    expect(requests).toHaveLength(3);
  });

  it("drops stale out-of-order comparison completions when a newer version request supersedes them", async () => {
    const pending = new Map<string, (value: SourceComparison) => void>();
    const { nav, requests } = mountVersionBindings(
      (req) =>
        new Promise<SourceComparison>((resolve) => {
          const key = req.source.kind === "version"
            ? req.source.version_id
            : req.source.kind === "effect"
              ? req.source.effect_id
              : req.source.kind;
          pending.set(key, resolve);
        }),
    );

    // Issue older request (v3) first, then supersede it with v1 before v3 settles.
    expect(invokeCommand("files.previousVersion")).toBe("ran");
    await vi.waitFor(() => expect(pending.has("v3")).toBe(true));

    nav.selectStoredVersion(v1);
    await vi.waitFor(() => expect(pending.has("v1")).toBe(true));
    expect(requests.map((r) => r.source)).toEqual([
      { kind: "version", version_id: "v3" },
      { kind: "version", version_id: "v1" },
    ]);

    // Newer request (v1) settles first.
    pending.get("v1")!(comparisonFor("v1"));
    await vi.waitFor(() => expect(nav.versionForBuffer(BUFFER)?.versionId).toBe("v1"));

    // Late completion of superseded v3 must not overwrite v1.
    pending.get("v3")!(comparisonFor("v3"));
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(nav.versionForBuffer(BUFFER)?.versionId).toBe("v1");
    expect(nav.versionForBuffer(BUFFER)?.sha256).toBe("sha-after-v1");
  });

  it("returns to Current via files.currentVersion from a loaded historical version", async () => {
    const { nav } = mountVersionBindings();

    nav.selectStoredVersion(v2);
    await vi.waitFor(() => expect(nav.versionForBuffer(BUFFER)?.versionId).toBe("v2"));

    expect(invokeCommand("files.currentVersion")).toBe("ran");
    expect(nav.versionForBuffer(BUFFER)).toBeNull();
  });

  it("toggles comparable versions and returns to current when the earlier side is unavailable", () => {
    const shown: FileVersionView = {
      versionId: "v1",
      fileId: "f1",
      rootId: "r1",
      path: "src/main.ts",
      op: "write",
      ts: "2026-08-24T12:00:00Z",
      beforeAvailability: "available",
      availability: "available",
      sha256: null,
      sizeBytes: 2,
      source: { kind: "text", before: "", after: "v1" },
      initialComparison: "current",
    };
    expect(selectedVersionComparison(PROJECT, KEY)).toBeNull();
    expect(toggleVersionComparison(PROJECT, KEY, shown)).toBe("before");
    expect(toggleVersionComparison(PROJECT, KEY, shown)).toBe("current");
    expect(toggleVersionComparison(PROJECT, KEY, { ...shown, beforeAvailability: "absent" })).toBe("before");
    const missing = { ...shown, beforeAvailability: "unavailable" as const };
    expect(toggleVersionComparison(PROJECT, KEY, missing)).toBe("current");
    expect(toggleVersionComparison(PROJECT, KEY, missing)).toBe("current");
    expect(selectedVersionComparison(PROJECT, KEY)).toBe("current");
  });
});
