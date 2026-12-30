import { beginSourceNavigation } from "./source-navigation-intent.ts";
import type { SourceDirListing } from "../../api/types.ts";
import { LycaonApiError } from "../../api/http.ts";
import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  openSourceLocation,
  registerOpenSourceProjectLookup,
  registerOpenSourceSink,
  resetOpenSourceForTests,
} from "./open-source.ts";
import { displaySourcePath, exactRootAddress } from "../../api/project-path.ts";
import {
  resetExternalOpenPrefsForTests,
} from "../../settings/editor/external-open-prefs.ts";

const roots = {
  roots: [{ id: "root-1", path: "/Users/me/repo", is_primary: true }],
};

describe("openSourceLocation", () => {
  beforeEach(() => {
    resetOpenSourceForTests();
    resetExternalOpenPrefsForTests();
  });

  it("no-ops when the target names no path", async () => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    registerOpenSourceProjectLookup(() => roots);

    const got = await openSourceLocation({
      intent: "transient",
      projectId: "p1",
    });

    expect(got).toEqual({ status: "noop", reason: "no_path" });
    expect(sink).not.toHaveBeenCalled();
  });

  // The job id locates edits in the worker overlay.
  it("carries the worker job id onto the in-app request", async () => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    registerOpenSourceProjectLookup(() => roots);

    await openSourceLocation({
      intent: "transient",
      projectId: "p1",
      address: displaySourcePath("internal/cli/root.go"),
      jobId: "job-9",
    });

    expect(sink).toHaveBeenCalledWith(
      expect.objectContaining({ path: "internal/cli/root.go", jobId: "job-9" }),
    );
  });

  // The source read carries deletion history; navigation only addresses the path.
  it("opens an absent path in the app", async () => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    registerOpenSourceProjectLookup(() => roots);
    const result = await openSourceLocation({ projectId: "p1", address: displaySourcePath("gone.ts"), line: 12, intent: "permanent" });
    expect(result.status).toBe("opened-in-app");
    expect(sink).toHaveBeenCalledWith(expect.objectContaining({ path: "gone.ts", line: 12 }));
    expect(sink.mock.calls[0]![0]).not.toHaveProperty("fileId");
    expect(sink.mock.calls[0]![0]).not.toHaveProperty("versionId");
  });

  it("omits jobId when the edit was not made on a worker branch", async () => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    registerOpenSourceProjectLookup(() => roots);

    await openSourceLocation({
      intent: "transient", projectId: "p1", address: displaySourcePath("src/a.ts") });

    expect(sink.mock.calls[0]![0]).not.toHaveProperty("jobId");
  });

  it("dispatches in-app sink by default after resolve", async () => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    registerOpenSourceProjectLookup(() => roots);

    const got = await openSourceLocation({
      intent: "transient",
      projectId: "p1",
      address: displaySourcePath("src/a.ts"),
      line: 12,
    });

    expect(got).toEqual({ status: "opened-in-app" });
    expect(sink).toHaveBeenCalledWith({
      intent: "transient",
      projectId: "p1",
      path: "src/a.ts",
      absolutePath: "/Users/me/repo/src/a.ts",
      rootId: "root-1",
      line: 12,
    });
  });

  it("preserves trailing spaces in exact file paths", async () => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    registerOpenSourceProjectLookup(() => roots);

    const got = await openSourceLocation({
      intent: "transient",
      projectId: "p1",
      address: exactRootAddress("root-1", "a "),
    });

    expect(got).toEqual({ status: "opened-in-app" });
    expect(sink).toHaveBeenCalledWith({
      intent: "transient",
      projectId: "p1",
      path: "a ",
      absolutePath: "/Users/me/repo/a ",
      rootId: "root-1",
    });
  });

  it("preserves a durable root binding for duplicate multi-root paths", async () => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    registerOpenSourceProjectLookup(() => ({
      roots: [
        { id: "root-1", path: "/Users/me/repo", is_primary: true },
        { id: "root-2", path: "/Users/me/other", is_primary: false },
      ],
    }));

    await openSourceLocation({
      intent: "transient",
      projectId: "p1",
      address: exactRootAddress("root-2", "src/a.ts"),
    });

    expect(sink).toHaveBeenCalledWith(expect.objectContaining({
      absolutePath: "/Users/me/other/src/a.ts",
      rootId: "root-2",
    }));
  });

  it("keeps file navigation in the app independently of external editor settings", async () => {
    resetExternalOpenPrefsForTests({ externalEditor: "vscode" });
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    registerOpenSourceProjectLookup(() => roots);
    const result = await openSourceLocation({ intent: "transient", projectId: "p1", address: displaySourcePath("src/a.ts"), line: 3 });
    expect(result).toEqual({ status: "opened-in-app" });
    expect(sink).toHaveBeenCalledWith(expect.objectContaining({ path: "src/a.ts", line: 3 }));
  });

  it("fails closed when resolve misses roots", async () => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    registerOpenSourceProjectLookup(() => roots);

    const got = await openSourceLocation(
      { intent: "transient", projectId: "p1", address: displaySourcePath("/tmp/outside.ts") },
    );

    expect(got).toEqual({ status: "noop", reason: "resolve_failed" });
    expect(sink).not.toHaveBeenCalled();
  });

  it("fails closed when project lookup misses", async () => {
    registerOpenSourceProjectLookup(() => undefined);
    const got = await openSourceLocation({
      intent: "transient",
      projectId: "missing",
      address: displaySourcePath("a.ts"),
    });
    expect(got).toEqual({ status: "noop", reason: "no_project" });
  });
});


describe("source navigation actions", () => {
  beforeEach(() => {
    resetOpenSourceForTests();
    resetExternalOpenPrefsForTests();
    registerOpenSourceProjectLookup(() => ({ roots: [
      { id: "primary", path: "/repo", is_primary: true },
      { id: "other", path: "/other", label: "other" },
    ] }));
  });

  it.each(["@other/src/file.ts", "/other/src/file.ts"])("normalizes %s to one root-relative destination", async (path) => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    await openSourceLocation({ projectId: "p", address: displaySourcePath(path), intent: "permanent" });
    expect(sink).toHaveBeenCalledWith(expect.objectContaining({ rootId: "other", path: "src/file.ts" }));
  });

  it.each([".", "./", "src/..", "/repo", "@other", "@other/."])("reveals root %s without opening an editor buffer", async (path) => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    await openSourceLocation({ projectId: "p", address: displaySourcePath(path), intent: "permanent" });
    expect(sink).toHaveBeenCalledWith(expect.objectContaining({ action: "reveal", entryKind: "folder", path: ".", rootId: path.startsWith("@") ? "other" : "primary" }));
  });

  const listings = ["file", "folder", "absent", "parent absent"] as const;
  const histories = ["retained", "none"] as const;
  const names = ["docs.v2", ".config", "Makefile", "docs.v2/"];
  const workspaces = {
    project: {},
    worker: { jobId: "job-1", workspaceKey: "key-1", expectedIncarnation: "inc-1" },
    "worker without a workspace key": { jobId: "job-1" },
  } as const;
  const scopes = Object.keys(workspaces) as (keyof typeof workspaces)[];
  const actions = ["open", "reveal"] as const;
  const kindCases = listings.flatMap((listing) => histories.flatMap((history) => names.flatMap((name) =>
    scopes.flatMap((scope) => actions.map((action) => ({ listing, history, name, scope, action }))))));
  const notFound = () => new LycaonApiError("file not found", 404, "source_not_found");

  it.each(kindCases)("takes an untyped path's kind from its host workspace: $listing with $history history, $name in $scope, $action", async ({ listing, history, name, scope, action }) => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    const leaf = name.replace(/\/+$/, "");
    const browseProjectSource = listing === "parent absent"
      ? vi.fn().mockRejectedValue(notFound())
      : vi.fn().mockResolvedValue({ entries: listing === "absent" ? [{ name: `${leaf}.other`, is_dir: false }] : [{ name: leaf, is_dir: listing === "folder" }] });
    const getProjectSource = history === "retained"
      ? vi.fn().mockResolvedValue({ deleted: { root_id: "other", path: `src/${leaf}` } })
      : vi.fn().mockRejectedValue(notFound());
    const workspace = workspaces[scope];
    const result = await openSourceLocation(
      { projectId: "p", address: displaySourcePath(`@other/src/${name}`), entryKind: "unknown", intent: "permanent", action, sessionId: "s-1", ...workspace },
      { client: { browseProjectSource, getProjectSource } },
    );
    const worker = "jobId" in workspace;
    const listed = !worker || ("workspaceKey" in workspace && action === "open");
    if (!listed) {
      // A worker location never reveals in the project tree, and without a workspace key it has no listing.
      expect(result.status).toBe("rejected");
      expect(browseProjectSource).not.toHaveBeenCalled();
      expect(sink).not.toHaveBeenCalled();
      return;
    }
    const listingScope = "workspaceKey" in workspace
      ? { workspaceKey: workspace.workspaceKey, expectedIncarnation: workspace.expectedIncarnation }
      : {};
    expect(browseProjectSource).toHaveBeenCalledWith("p", { rootId: "other", dir: "src", ...listingScope }, "s-1");
    const absent = listing === "absent" || listing === "parent absent";
    // Only the project read keeps deletion history, and only an absent entry asks it.
    const historyRead = absent && !worker;
    if (historyRead) expect(getProjectSource).toHaveBeenCalledWith("p", `src/${leaf}`, { rootId: "other", includeDeleted: true, sessionId: "s-1" });
    else expect(getProjectSource).not.toHaveBeenCalled();
    const kind = absent ? (historyRead && history === "retained" ? "file" : "missing") : listing;
    if (kind === "missing") {
      expect(result).toEqual({ status: "noop", reason: "missing" });
      expect(sink).not.toHaveBeenCalled();
      return;
    }
    if (worker && kind === "folder") {
      expect(result.status).toBe("rejected");
      expect(sink).not.toHaveBeenCalled();
      return;
    }
    expect(result).toEqual({ status: "opened-in-app" });
    const request = sink.mock.calls[0]![0];
    expect(request).toMatchObject({ rootId: "other", path: `src/${leaf}`, ...workspace });
    if (action === "open" && kind === "file") expect(request).not.toHaveProperty("action");
    else expect(request).toMatchObject({ action: "reveal", entryKind: kind });
  });

  it("does not let a slow directory lookup override a newer click", async () => {
    let finish!: (value: SourceDirListing) => void;
    const browseProjectSource = vi.fn(() => new Promise<SourceDirListing>((resolve) => { finish = resolve; }));
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    const pending = openSourceLocation({ projectId: "p", address: displaySourcePath("old"), entryKind: "unknown", intent: "permanent" }, { client: { browseProjectSource, getProjectSource: vi.fn() } });
    await openSourceLocation({ projectId: "p", address: displaySourcePath("new.ts"), intent: "permanent" });
    finish({ entries: [{ name: "old", is_dir: true }] } as SourceDirListing);
    expect(await pending).toEqual({ status: "superseded" });
    expect(sink).toHaveBeenCalledTimes(1);
    expect(sink).toHaveBeenCalledWith(expect.objectContaining({ path: "new.ts" }));
  });

  it("reports a failed directory lookup without creating a broken buffer", async () => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    const failure = new Error("Source unavailable");
    const result = await openSourceLocation({ projectId: "p", address: displaySourcePath("src"), entryKind: "unknown", intent: "permanent" }, {
      client: { browseProjectSource: vi.fn().mockRejectedValue(failure), getProjectSource: vi.fn() },
    });
    expect(result).toEqual({
      status: "rejected",
      kind: "lookup_failed",
      reason: "Source unavailable",
      error: failure,
    });
    expect(sink).not.toHaveBeenCalled();
  });

  it.each(["open", "reveal"] as const)("routes folder %s through the same in-app sink", async (action) => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    await openSourceLocation({ projectId: "p", address: displaySourcePath("src"), entryKind: "folder", intent: "permanent", action });
    expect(sink).toHaveBeenCalledWith(expect.objectContaining({ action: "reveal", entryKind: "folder", path: "src" }));
  });

  it("retains only the latest request before the workspace mounts", async () => {
    await openSourceLocation({ projectId: "p", address: displaySourcePath("src"), entryKind: "folder", intent: "permanent" });
    await openSourceLocation({ projectId: "p", address: displaySourcePath("file.ts"), intent: "permanent" });
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    expect(sink).toHaveBeenCalledTimes(1);
    expect(sink).toHaveBeenCalledWith(expect.objectContaining({ path: "file.ts" }));
  });

  it("drops a queued destination after a newer navigation elsewhere", async () => {
    await openSourceLocation({ projectId: "p", address: displaySourcePath("older.ts"), intent: "permanent" });
    beginSourceNavigation();
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    expect(sink).not.toHaveBeenCalled();
  });

  it("refuses worker tree reveal without routing to the primary tree", async () => {
    const sink = vi.fn();
    registerOpenSourceSink(sink);
    const result = await openSourceLocation({ projectId: "p", address: displaySourcePath("file.ts"), jobId: "worker", action: "reveal", intent: "permanent" });
    expect(result.status).toBe("rejected");
    expect(sink).not.toHaveBeenCalled();
  });
});
