// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { createRoot } from "solid-js";
import { filesControllerFixture, controllerSource } from "../../test/files-controller-fixture.ts";
import { createBufferLoading } from "./files-buffer-loading.ts";
import { openFileBufferSource } from "../source/files-source-read.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "./project-files-buffer-lifecycle.ts";
import { resetFileVersionSelectionForTests, selectedFileVersion, setSelectedFileVersion } from "../history/files-version-selection.ts";
import type { FileVersionView } from "../history/file-version.ts";
import { fileBufferKey } from "../components/project-files-model.ts";

vi.mock("../source/files-source-read.ts", () => ({
  openFileBufferSource: vi.fn(),
}));

afterEach(() => {
  resetProjectFilesForTests();
  resetFileVersionSelectionForTests();
  vi.clearAllMocks();
});

const WALK_VERSION: FileVersionView = {
  versionId: "walk-effect-1",
  fileId: "file-a",
  rootId: "root",
  path: "a.ts",
  op: "write",
  ts: "2026-12-07T00:00:00Z",
  sha256: "sha-after",
  sizeBytes: 31,
  availability: "available",
  beforeAvailability: "available",
  source: { kind: "text", before: 'export const initial = "a.ts";\n', after: 'export const updated = "a.ts";\n' },
};

it("preserves a historical version selected on an existing file-keyed tab when a provisional path load merges into it", async () => {
  const f = filesControllerFixture("merge-preserves-version");
  let resolveOpen!: (value: Awaited<ReturnType<typeof openFileBufferSource>>) => void;
  const deferred = new Promise<Awaited<ReturnType<typeof openFileBufferSource>>>((resolve) => { resolveOpen = resolve; });
  vi.mocked(openFileBufferSource).mockReturnValueOnce(deferred);

  const provisionalKey = openFilesBuffer(f.projectId, {
    rootId: "root",
    rootLabel: "Root",
    path: "a.ts",
    intent: "permanent",
  });
  let dispose!: () => void;
  const load = createRoot((end) => {
    dispose = end;
    return createBufferLoading({
      ...f.scope,
      live: () => true,
      filesWorkspaceId: () => "workspace",
      dropFileVersionState: vi.fn(),
      loadVersionHistory: vi.fn(),
      setSaveError: vi.fn(),
      refreshProjectWorkspace: () => false,
    });
  });
  try {
    load.loadBuffer(f.state().byKey[provisionalKey]!);

    // Walk opens the file-keyed tab and selects its historical version while the provisional load is still in flight.
    const fileKey = openFilesBuffer(f.projectId, {
      rootId: "root",
      rootLabel: "Root",
      fileId: "file-a",
      path: "a.ts",
      intent: "transient",
    });
    setSelectedFileVersion(f.projectId, fileKey, WALK_VERSION);

    resolveOpen({
      source: { ...controllerSource('export const updated = "a.ts";\n'), file_id: "file-a", path: "a.ts" },
      offline: false,
    });
    await vi.waitFor(() => expect(f.state().byKey[provisionalKey]).toBeUndefined());
    expect(selectedFileVersion(f.projectId, fileKey)).toEqual(WALK_VERSION);
  } finally {
    dispose();
  }
});

it("clears stale version selection when a provisional path load rekeys to an absent file-keyed tab", async () => {
  const f = filesControllerFixture("rekey-clears-stale");
  const fileKey = fileBufferKey("root", "a.ts", undefined, "file-a");
  setSelectedFileVersion(f.projectId, fileKey, WALK_VERSION);

  vi.mocked(openFileBufferSource).mockResolvedValueOnce({
    source: { ...controllerSource('export const updated = "a.ts";\n'), file_id: "file-a", path: "a.ts" },
    offline: false,
  });

  const provisionalKey = openFilesBuffer(f.projectId, {
    rootId: "root",
    rootLabel: "Root",
    path: "a.ts",
    intent: "permanent",
  });
  let dispose!: () => void;
  const load = createRoot((end) => {
    dispose = end;
    return createBufferLoading({
      ...f.scope,
      live: () => true,
      filesWorkspaceId: () => "workspace",
      dropFileVersionState: vi.fn(),
      loadVersionHistory: vi.fn(),
      setSaveError: vi.fn(),
      refreshProjectWorkspace: () => false,
    });
  });
  try {
    load.loadBuffer(f.state().byKey[provisionalKey]!);

    await vi.waitFor(() => expect(f.state().byKey[fileKey]?.loading).toBe(false));
    expect(selectedFileVersion(f.projectId, fileKey)).toBeNull();
  } finally {
    dispose();
  }
});
