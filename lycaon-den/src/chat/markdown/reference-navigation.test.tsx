import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { NavigationReference, NavigationTarget } from "../../api/types.ts";
import { adoptFilesWorkspaceRoots } from "../../files/source/adopt-files-workspace-roots.ts";
import { resetProjectFilesForTests } from "../../files/documents/project-files-buffer-lifecycle.ts";
import { buildProseNavigationIndex } from "./prose-navigation-index.ts";
import { createReferenceNavigation } from "./reference-navigation.ts";
import { openSourceLocation, registerOpenSourceProjectLookup, registerOpenSourceSink, resetOpenSourceForTests } from "../../platform/navigation/open-source.ts";

const target: NavigationTarget = { project_id: "p", root_id: "r", path: "file.ts", entry_kind: "file" };
const resolved: NavigationReference = { id: "ref", syntax: "code", mention: "file.ts", explicit: true, status: "resolved", ...target };
const cleanups: (() => void)[] = [];
function controller(resolve: (id: string, index?: number) => Promise<NavigationReference | undefined>, known = resolved, cancel = () => {}) {
  const [scope, setScope] = createSignal("message-1");
  const actions = createRoot((dispose) => {
    cleanups.push(dispose);
    return createReferenceNavigation({ scope, resolve, cancel, navigation: () => buildProseNavigationIndex([known]) });
  });
  flush();
  return { ...actions, setScope };
}
function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => { resolve = done; });
  return { promise, resolve };
}

describe("reference navigation", () => {
  const anchor = document.createElement("button");
  const sink = vi.fn();
  beforeEach(() => {
    resetOpenSourceForTests(); sink.mockReset();
    registerOpenSourceProjectLookup(() => ({ roots: [{ id: "r", path: "/repo" }] }));
    registerOpenSourceSink(sink);
  });
  afterEach(() => {
    for (const dispose of cleanups.splice(0)) dispose();
    resetProjectFilesForTests();
  });

  it.each(["open", "reveal"] as const)("revalidates the candidate before applying %s", async (action) => {
    const resolve = vi.fn(async () => resolved);
    const actions = controller(resolve, { ...resolved, status: "ambiguous", candidates: [target] });
    await actions.activate(anchor, "ref", action);
    expect(resolve).not.toHaveBeenCalled();
    await actions.choose(target);
    expect(resolve).toHaveBeenCalledWith("ref", 0);
    expect(sink).toHaveBeenCalledWith(expect.objectContaining({ path: "file.ts", ...(action === "reveal" ? { action: "reveal" } : { intent: "permanent" }) }));
    expect(actions.displayedChooser()).toBeUndefined();
  });

  it("opens the host-resolved file from its registered checkout", async () => {
    adoptFilesWorkspaceRoots("p", {
      workspace_id: "ws", session_scoped: true, outside_root_id: "outside",
      inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
      roots: [{
        id: "r", path: "/sibling", repo_id: "repo", branch_id: "worktree:checkout", worktree_id: "checkout",
        watch: { state: "live", recursive: true, unwatched_directories: 0 },
      }],
    });
    const actions = controller(async () => ({ ...resolved, repo_id: "repo", worktree_id: "checkout" }));
    await actions.activate(anchor, "ref", "open");
    expect(sink).toHaveBeenCalledWith(expect.objectContaining({
      rootId: "r", path: "file.ts", absolutePath: "/sibling/file.ts",
      repoId: "repo", worktreeId: "checkout", selectCheckout: true,
    }));
  });

  it("does not open an earlier message's link after a newer navigation", async () => {
    const pending = deferred<NavigationReference>();
    const first = controller(() => pending.promise);
    const started = first.activate(anchor, "ref", "open");
    await openSourceLocation({ projectId: "p", path: "newer.ts", intent: "permanent" });
    pending.resolve(resolved);
    await started;
    expect(sink).toHaveBeenCalledTimes(1);
    expect(sink).toHaveBeenLastCalledWith(expect.objectContaining({ path: "newer.ts" }));
    expect(first.displayedChooser()).toBeUndefined();
  });

  it("ignores completion after the source message changes", async () => {
    const pending = deferred<NavigationReference>();
    const actions = controller(() => pending.promise);
    const started = actions.activate(anchor, "ref", "reveal");
    actions.setScope("message-2");
    flush();
    pending.resolve(resolved);
    await started;
    expect(sink).not.toHaveBeenCalled();
  });

  it("ends the lookup when the person closes it", async () => {
    const pending = deferred<NavigationReference>();
    const cancel = vi.fn();
    const actions = controller(() => pending.promise, resolved, cancel);
    const started = actions.activate(anchor, "ref", "open");
    cancel.mockClear();
    actions.dismiss();
    expect(cancel).toHaveBeenCalledTimes(1);
    pending.resolve(resolved);
    await started;
    expect(sink).not.toHaveBeenCalled();
  });

  it("ends a running lookup when the person chooses among candidates of another link", async () => {
    const cancel = vi.fn();
    const actions = controller(async () => resolved, { ...resolved, status: "ambiguous", candidates: [target] }, cancel);
    cancel.mockClear();
    await actions.activate(anchor, "ref", "open");
    expect(cancel).toHaveBeenCalledTimes(1);
    expect(actions.displayedChooser()?.reference?.candidates).toEqual([target]);
  });

  it("keeps unavailable results in the chooser without fabricating a destination", async () => {
    const actions = controller(async () => ({ ...resolved, status: "missing" }));
    await actions.activate(anchor, "ref", "reveal");
    expect(actions.displayedChooser()?.reference?.status).toBe("missing");
    expect(sink).not.toHaveBeenCalled();
  });

  it("shows unavailable notice when a previously resolved outside link is hidden", async () => {
    registerOpenSourceProjectLookup(() => ({ roots: [], outsideRootId: "outside" }));
    const outsideResolved: NavigationReference = {
      id: "ref", syntax: "code", mention: "/tmp/scratch/a.yml", explicit: false,
      status: "resolved", project_id: "p", root_id: "outside", path: "tmp/scratch/a.yml", entry_kind: "file",
    };
    const actions = controller(
      async () => ({ ...outsideResolved, status: "unavailable" }),
      outsideResolved,
    );
    await actions.activate(anchor, "ref", "open");
    expect(actions.displayedChooser()?.reference?.status).toBe("unavailable");
    expect(sink).not.toHaveBeenCalled();
  });

  it("reveals an outside folder reference in the tree rather than opening it in the editor", async () => {
    registerOpenSourceProjectLookup(() => ({ roots: [], outsideRootId: "outside" }));
    const folderRef: NavigationReference = {
      id: "ref", syntax: "code", mention: "/tmp/scratch/prometheus", explicit: false,
      status: "resolved", project_id: "p", root_id: "outside", path: "tmp/scratch/prometheus", entry_kind: "folder",
    };
    const actions = controller(async () => folderRef, folderRef);
    await actions.activate(anchor, "ref", "open");
    expect(sink).toHaveBeenCalledWith(expect.objectContaining({
      projectId: "p", rootId: "outside", path: "tmp/scratch/prometheus", entryKind: "folder", action: "reveal",
    }));
  });
});
