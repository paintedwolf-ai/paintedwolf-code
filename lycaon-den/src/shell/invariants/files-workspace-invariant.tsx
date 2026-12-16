import { render, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { expect, vi } from "vitest";
import type { SourceBrowseTarget } from "../../api/http-capabilities/source.ts";
import type { SourceWorkspace } from "../../api/types.ts";
import {
  PROJECT,
  ROOTS,
  resetProjectFilesViewTest,
  sourceWorkspace,
} from "../../files/components/project-files-view-test-harness.ts";
import { createFilesWorkspace } from "../../files/source/files-workspace.ts";
import { stubClient } from "../../test/client-fixture.ts";

export async function assertFilesChat01(): Promise<void> {
  resetProjectFilesViewTest();
  const [chat, setChat] = createSignal("first");
  const [project, setProject] = createSignal(PROJECT);
  const [roots, setRoots] = createSignal(ROOTS);
  let resolve!: (workspace: SourceWorkspace) => void;
  let workspaceId = "";
  const getSourceWorkspace = vi.fn(
    () => new Promise<SourceWorkspace>((done) => { resolve = done; }),
  );
  const browseProjectSource = vi.fn(async (_project: string, input: SourceBrowseTarget, _session?: string) => ({
    workspace_id: workspaceId,
    root_id: input.rootId,
    dir: input.dir,
    watch_complete: true,
    entries: [],
  }));
  const restoreHotExit = vi.fn(() => false);
  const client = stubClient({ getSourceWorkspace, browseProjectSource });
  let workspace!: ReturnType<typeof createFilesWorkspace>;
  const mounted = render(() => {
    workspace = createFilesWorkspace({
      get projectId() { return project(); },
      chatSessionId: chat,
      roots,
      client: () => client,
      reachable: () => true,
      restoreHotExit,
    });
    return <output>{workspace.filesWorkspaceId()}</output>;
  });

  async function publish(id: string, scoped: boolean, retained: boolean): Promise<void> {
    flush();
    expect(getSourceWorkspace).toHaveBeenCalledExactlyOnceWith(project(), chat());
    getSourceWorkspace.mockClear();
    expect(workspace.workspaceSettled()).toBe(retained);
    restoreHotExit.mockClear();
    workspaceId = id;
    resolve(sourceWorkspace(id, roots(), scoped));
    await waitFor(() => {
      expect(restoreHotExit).toHaveBeenCalled();
      expect(workspace.workspaceSettled()).toBe(true);
      expect(workspace.filesWorkspaceId()).toBe(id);
    });
    expect(workspace.filesSourceAddress()).toBe(scoped ? chat() : undefined);
  }

  try {
    await publish("shared", false, false);
    expect(browseProjectSource).toHaveBeenCalledWith(PROJECT, expect.anything(), undefined);
    const previousRoots = workspace.filesRoots();
    browseProjectSource.mockClear();
    setChat("second");
    await publish("shared", false, true);
    expect(workspace.filesRoots()).toBe(previousRoots);
    expect(browseProjectSource).not.toHaveBeenCalled();

    setChat("third");
    await publish("private", true, true);
    expect(browseProjectSource).toHaveBeenCalledWith(PROJECT, expect.anything(), chat());
    setRoots(ROOTS.map((root) => ({ ...root, path: root.path + "/other" })));
    await publish("relocated", true, false);
    setProject("another-project");
    await publish("other", true, false);
    expect(browseProjectSource).toHaveBeenCalledWith(project(), expect.anything(), chat());
  } finally {
    mounted.unmount();
    resetProjectFilesViewTest();
  }
}
