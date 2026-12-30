import { describe, expect, it, vi, beforeEach } from "vitest";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { SourcePathLink } from "./SourcePathLink.tsx";
import { SourceUrlLink } from "./SourceUrlLink.tsx";
import { createSignal, flush } from "solid-js";
import { NoticeReporterProvider } from "../../notices/notice-reporter.tsx";
import { createNoticeStore } from "../../notices/notice-store.ts";
import { projectScope } from "../../notices/notice-scope.ts";
import { SourceContextProvider } from "./annotations/source-context.ts";
import { LycaonApiError } from "../../api/http.ts";
import { clearOutsideRoot, recordOutsideRoot } from "../../files/source/outside-namespace.ts";

const openSourceLocation = vi.hoisted(() => vi.fn());
const confirmAndOpenExternalLink = vi.hoisted(() => vi.fn());
const browseProjectSource = vi.hoisted(() => vi.fn());
const getProjectSource = vi.hoisted(() => vi.fn());

vi.mock("../../platform/navigation/open-source.ts", async (importOriginal) => ({
  ...await importOriginal<typeof import("../../platform/navigation/open-source.ts")>(), openSourceLocation,
}));
vi.mock("../../platform/connection/app-connection.ts", () => ({ getLycaonClient: () => ({ browseProjectSource, getProjectSource }) }));

vi.mock("../../platform/desktop/external-link.ts", async (importOriginal) => {
  const actual =
    await importOriginal<typeof import("../../platform/desktop/external-link.ts")>();
  return {
    ...actual,
    confirmAndOpenExternalLink,
  };
});

describe("SourcePathLink", () => {
  beforeEach(() => {
    openSourceLocation.mockReset();
    openSourceLocation.mockResolvedValue({ status: "opened-in-app" });
    browseProjectSource.mockReset();
    getProjectSource.mockReset();
    getProjectSource.mockRejectedValue(new LycaonApiError("file not found", 404, "source_not_found"));
  });

  it("explains an outside-root path with an actionable sentence-case notice without making a host open request", () => {
    const store = createNoticeStore();
    render(() => <NoticeReporterProvider reporter={store.reporterFor(projectScope("p1"))}>
      <SourcePathLink projectId="p1" path="/home/person/settings.json" rootRefs={[{ id: "root", path: "/repo" }]} />
    </NoticeReporterProvider>);
    fireEvent.click(screen.getByTestId("source-path-link"));
    expect(openSourceLocation).not.toHaveBeenCalled();
    const notices = [...store.index().values()].flat();
    expect(notices).toHaveLength(1);
    expect(notices[0]!.title).not.toBe("Could not complete request");
    expect(notices[0]!.message).not.toContain("no more detail");
    expect(notices[0]!.message).toContain("/home/person/settings.json");
    expect(notices[0]!.message).toContain("outside the attached project folders");
    expect(notices[0]!.message).not.toContain("Attach");
    expect(notices[0]!.suggestedAction).toContain("Attach its folder");
  });

  it("reports actionable sentence-case notices for missing, unavailable, and worker-rejected opens", async () => {
    const store = createNoticeStore();
    openSourceLocation.mockResolvedValueOnce({ status: "noop", reason: "missing" });
    openSourceLocation.mockResolvedValueOnce({ status: "noop", reason: "resolve_failed" });
    openSourceLocation.mockResolvedValueOnce({
      status: "rejected",
      kind: "worker_outside_tree",
      reason: "This location belongs to a worker workspace, outside the project tree.",
    });
    render(() => <NoticeReporterProvider reporter={store.reporterFor(projectScope("p1"))}>
      <SourcePathLink projectId="p1" path="missing.ts" rootRefs={[{ id: "root", path: "/repo" }]} />
    </NoticeReporterProvider>);
    fireEvent.click(screen.getByTestId("source-path-link"));
    await vi.waitFor(() => expect([...store.index().values()].flat()).toHaveLength(1));
    const missingNotice = [...store.index().values()].flat()[0]!;
    expect(missingNotice.title).not.toBe("Could not complete request");
    expect(missingNotice.message).toContain("missing from the attached project folders");

    fireEvent.click(screen.getByTestId("source-path-link"));
    await vi.waitFor(() => expect([...store.index().values()].flat()).toHaveLength(2));
    const unavailableNotice = [...store.index().values()].flat()[1]!;
    expect(unavailableNotice.title).not.toBe("Could not complete request");
    expect(unavailableNotice.message).toContain("unavailable in the attached project folders");

    fireEvent.click(screen.getByTestId("source-path-link"));
    await vi.waitFor(() => expect([...store.index().values()].flat()).toHaveLength(3));
    const rejectedNotice = [...store.index().values()].flat()[2]!;
    expect(rejectedNotice.code).toBe("worker_workspace_outside_tree");
    expect(rejectedNotice.title).toBe("Location is in a worker workspace");
    expect(rejectedNotice.message).toContain("worker workspace, outside the project tree");
    expect(rejectedNotice.suggestedAction).toContain("Workers section");
  });

  it("keeps missing outside locations distinct from missing attached paths", async () => {
    const store = createNoticeStore();
    openSourceLocation.mockResolvedValueOnce({ status: "noop", reason: "missing" });
    render(() => <NoticeReporterProvider reporter={store.reporterFor(projectScope("p1"))}>
      <SourcePathLink
        projectId="p1"
        path="/Users/person/notes/gone.log"
        navigationTarget={{
          project_id: "p1",
          root_id: "outside-root",
          path: "Users/person/notes/gone.log",
          file_id: "file-outside-1",
          entry_kind: "file",
        }}
        rootRefs={[{ id: "root", path: "/repo" }]}
      />
    </NoticeReporterProvider>);
    fireEvent.click(screen.getByTestId("source-path-link"));
    await vi.waitFor(() => expect([...store.index().values()].flat()).toHaveLength(1));
    const notice = [...store.index().values()].flat()[0]!;
    expect(notice.message).toBe("This outside path could not be found at its recorded location.");
  });

  it("routes unknown-kind host lookup failures through safe notice handling without leaking internal sentinels", async () => {
    const actual = await vi.importActual<typeof import("../../platform/navigation/open-source.ts")>(
      "../../platform/navigation/open-source.ts",
    );
    const store = createNoticeStore();
    const sentinel = "INTERNAL_SENTINEL_DB_CRASH_9981";
    browseProjectSource.mockRejectedValueOnce(new Error(sentinel));
    openSourceLocation.mockImplementationOnce((args, opts) =>
      actual.openSourceLocation(args, {
        ...opts,
        lookup: () => ({ roots: [{ id: "root", path: "/repo", is_primary: true }] }),
      }),
    );

    render(() => <NoticeReporterProvider reporter={store.reporterFor(projectScope("p1"))}>
      <SourcePathLink projectId="p1" path="mystery" entryKind="unknown" rootRefs={[{ id: "root", path: "/repo" }]} />
    </NoticeReporterProvider>);
    fireEvent.click(screen.getByTestId("source-path-link"));
    await vi.waitFor(() => expect([...store.index().values()].flat()).toHaveLength(1));
    const sentinelNotice = [...store.index().values()].flat()[0]!;
    expect(sentinelNotice.title).not.toContain(sentinel);
    expect(sentinelNotice.message).not.toContain(sentinel);
    expect(sentinelNotice.suggestedAction ?? "").not.toContain(sentinel);

    // Typed API error from host lookup preserves its structured API code.
    browseProjectSource.mockRejectedValueOnce(new LycaonApiError("Access denied", 403, "source_path_denied"));
    openSourceLocation.mockImplementationOnce((args, opts) =>
      actual.openSourceLocation(args, {
        ...opts,
        lookup: () => ({ roots: [{ id: "root", path: "/repo", is_primary: true }] }),
      }),
    );
    fireEvent.click(screen.getByTestId("source-path-link"));
    await vi.waitFor(() => expect([...store.index().values()].flat()).toHaveLength(2));
    const typedNotice = [...store.index().values()].flat()[1]!;
    expect(typedNotice.code).toBe("source_path_denied");
  });

  it("opens where its surface says: project, root and job come from the source context", () => {
    render(() => (
      <SourceContextProvider value={{ projectId: "ctx", rootRefs: [{ id: "r", path: "/repo" }], jobId: "job-1" }}>
        <SourcePathLink path="a.ts" />
      </SourceContextProvider>
    ));
    fireEvent.click(screen.getByTestId("source-path-link"));
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      projectId: "ctx",
      address: expect.objectContaining({ kind: "exact", rootId: "r" }),
      jobId: "job-1",
    }));
  });

  it("opens a job-only link in the workspace the host named for that job, and no other job's", () => {
    const workerWorkspace = { workspaceKey: "key-1", expectedIncarnation: "inc-1" };
    for (const linkJob of [undefined, "job-1", "job-2"] as const) {
      openSourceLocation.mockClear();
      const view = render(() => (
        <SourceContextProvider value={{ projectId: "ctx", rootRefs: [{ id: "r", path: "/repo" }], jobId: "job-1", workerWorkspace }}>
          <SourcePathLink path="a.ts" jobId={linkJob} />
        </SourceContextProvider>
      ));
      fireEvent.click(screen.getByTestId("source-path-link"));
      const args = openSourceLocation.mock.calls[0]?.[0];
      expect(args?.jobId).toBe(linkJob ?? "job-1");
      expect(args?.workspaceKey).toBe(linkJob === "job-2" ? undefined : "key-1");
      expect(args?.expectedIncarnation).toBe(linkJob === "job-2" ? undefined : "inc-1");
      view.unmount();
    }
  });

  it("keeps the context menu bound to the source that opened it", () => {
    const [path, setPath] = createSignal("first.ts");
    render(() => <SourcePathLink projectId="p1" path={path()} line={12}
      rootRefs={[{ id: "root-1", path: "/repo" }]} />);
    fireEvent.contextMenu(screen.getByTestId("source-path-link"));
    flush();
    setPath("second.ts");
    flush();
    fireEvent.click(screen.getByTestId("path-menu-open"));
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      address: { kind: "exact", rootId: "root-1", path: "first.ts" },
      line: 12,
    }));
  });

  it("keeps a changing label, click destination and menu on the same attached root", () => {
    const [path, setPath] = createSignal("@other/first");
    render(() => <SourcePathLink projectId="p1" path={path()} label={path()} rootRefs={[
      { id: "primary", path: "/repo", is_primary: true },
      { id: "other", path: "/elsewhere", label: "other" },
    ]} />);
    const link = screen.getByTestId("source-path-link");
    setPath("@other/second");
    flush();
    expect(link.textContent).toBe("@other/second");
    fireEvent.click(link);
    expect(openSourceLocation).toHaveBeenLastCalledWith(expect.objectContaining({
      address: { kind: "exact", rootId: "other", path: "second" },
    }));
    fireEvent.contextMenu(link);
    flush();
    fireEvent.click(screen.getByTestId("path-menu-open"));
    expect(openSourceLocation).toHaveBeenLastCalledWith(expect.objectContaining({
      address: { kind: "exact", rootId: "other", path: "second" },
    }));
  });

  it("opens a root link as a folder with a root-bound destination", () => {
    render(() => <SourcePathLink projectId="p1" rootId="other" path="." rootRefs={[
      { id: "primary", path: "/repo", is_primary: true },
      { id: "other", path: "/elsewhere" },
    ]} />);
    fireEvent.click(screen.getByTestId("source-path-link"));
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      address: { kind: "exact", rootId: "other", path: "." },
      entryKind: "folder",
    }));
  });

  it("stamps a path relative to its selected nested root", () => {
    render(() => <SourcePathLink projectId="p1" path="nested/file.ts" rootRefs={[
      { id: "primary", path: "/repo", is_primary: true },
      { id: "nested", path: "/repo/nested" },
    ]} />);
    const link = screen.getByTestId("source-path-link");
    expect(link.getAttribute("data-root-id")).toBe("nested");
    expect(link.getAttribute("data-den-source-path")).toBe("file.ts");
  });

  it("reports unresolvable transcript roots instead of trying a different app root", () => {
    const publish = vi.fn();
    render(() => <NoticeReporterProvider reporter={{ reportError: vi.fn(), publish }}>
      <SourcePathLink projectId="p1" path="@missing/file.ts" rootRefs={[{ id: "r", path: "/repo" }]} />
    </NoticeReporterProvider>);
    fireEvent.click(screen.getByTestId("source-path-link"));
    expect(openSourceLocation).not.toHaveBeenCalled();
    expect(publish).toHaveBeenCalledOnce();
    expect(publish).toHaveBeenCalledWith(expect.objectContaining({
      code: "source_path_unattached_root",
      title: "Folder is not attached",
      message: "@missing/file.ts refers to a folder that is not attached to this project.",
    }));
  });

  it("reveals an untyped directory through its context menu using the host kind", async () => {
    browseProjectSource.mockResolvedValue({ entries: [{ name: "folder", is_dir: true }] });
    render(() => <SourcePathLink projectId="p1" path="folder" entryKind="unknown" rootRefs={[{ id: "r", path: "/repo" }]} />);
    fireEvent.contextMenu(screen.getByTestId("source-path-link"));
    fireEvent.click(await screen.findByTestId("path-menu-reveal-tree"));
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      address: { kind: "exact", rootId: "r", path: "folder" },
      action: "reveal",
      entryKind: "folder",
    }));
  });

  it("reports identical missing notices for click and context menu on both project and outside paths, with distinct outcomes", async () => {
    const projectPublish = vi.fn();
    const outsidePublish = vi.fn();
    recordOutsideRoot("p-outside-parity", "outside-root");
    browseProjectSource.mockResolvedValue({ entries: [] });
    openSourceLocation.mockResolvedValue({ status: "noop", reason: "missing" });

    try {
      render(() => (
        <>
          <NoticeReporterProvider reporter={{ reportError: vi.fn(), publish: projectPublish }}>
            <SourcePathLink
              projectId="p-project-parity"
              path="docs.v2"
              entryKind="unknown"
              rootRefs={[{ id: "project-root", path: "/project-root" }]}
            />
          </NoticeReporterProvider>
          <NoticeReporterProvider reporter={{ reportError: vi.fn(), publish: outsidePublish }}>
            <SourcePathLink
              projectId="p-outside-parity"
              path="gone.log"
              entryKind="unknown"
              rootRefs={[{ id: "outside-root", path: "/outside-root" }]}
            />
          </NoticeReporterProvider>
        </>
      ));

      const [projectLink, outsideLink] = screen.getAllByTestId("source-path-link");
      fireEvent.click(projectLink!);
      await vi.waitFor(() => expect(projectPublish).toHaveBeenCalledOnce());
      fireEvent.contextMenu(projectLink!);
      await vi.waitFor(() => expect(projectPublish).toHaveBeenCalledTimes(2));

      fireEvent.click(outsideLink!);
      await vi.waitFor(() => expect(outsidePublish).toHaveBeenCalledOnce());
      fireEvent.contextMenu(outsideLink!);
      await vi.waitFor(() => expect(outsidePublish).toHaveBeenCalledTimes(2));

      const projectClick = projectPublish.mock.calls[0]?.[0];
      const projectMenu = projectPublish.mock.calls[1]?.[0];
      const outsideClick = outsidePublish.mock.calls[0]?.[0];
      const outsideMenu = outsidePublish.mock.calls[1]?.[0];

      expect(projectClick).toMatchObject({ code: "source_path_missing" });
      expect(projectMenu).toEqual(projectClick);
      expect(outsideClick).toMatchObject({ code: "source_path_missing" });
      expect(outsideMenu).toEqual(outsideClick);
      expect(outsideClick.message).not.toBe(projectClick.message);
      expect(screen.queryByTestId("path-menu-open")).toBeNull();
    } finally {
      clearOutsideRoot("p-outside-parity");
    }
  });

  it("offers no menu for an untyped worker path that carries no workspace key", async () => {
    const reportError = vi.fn();
    render(() => <NoticeReporterProvider reporter={{ reportError, publish: vi.fn() }}>
      <SourcePathLink projectId="p1" path="docs.v2" entryKind="unknown" jobId="job-1" rootRefs={[{ id: "r", path: "/repo" }]} />
    </NoticeReporterProvider>);
    fireEvent.contextMenu(screen.getByTestId("source-path-link"));
    await vi.waitFor(() => expect(reportError).toHaveBeenCalledOnce());
    expect(browseProjectSource).not.toHaveBeenCalled();
    expect(screen.queryByTestId("path-menu-open")).toBeNull();
  });

  it("lists an untyped path in the link's checkout for its context menu", async () => {
    browseProjectSource.mockResolvedValue({ entries: [{ name: "folder", is_dir: true }] });
    render(() => <SourcePathLink projectId="p1" path="folder" entryKind="unknown" worktreeId="wt-1" rootRefs={[{ id: "r", path: "/repo" }]} />);
    fireEvent.contextMenu(screen.getByTestId("source-path-link"));
    await screen.findByTestId("path-menu-open");
    expect(browseProjectSource).toHaveBeenCalledWith("p1", { rootId: "r", dir: ".", worktreeId: "wt-1" }, undefined);
  });

  it("opens the menu's resolved directory after the displayed path changes", async () => {
    browseProjectSource.mockResolvedValue({ entries: [{ name: "folder", is_dir: true }] });
    const [path, setPath] = createSignal("folder");
    render(() => <SourcePathLink projectId="p1" path={path()} entryKind="unknown"
      rootRefs={[{ id: "r", path: "/repo" }]} />);
    fireEvent.contextMenu(screen.getByTestId("source-path-link"));
    const open = await screen.findByTestId("path-menu-open");
    setPath("another-folder");
    fireEvent.click(open);
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      address: { kind: "exact", rootId: "r", path: "folder" },
      entryKind: "folder",
    }));
    expect(browseProjectSource).toHaveBeenCalledOnce();
  });

  it("opens path:line on click", async () => {
    render(() => (
      <SourcePathLink projectId="p1" path="pkg/x.go" line={4} />
    ));
    fireEvent.click(screen.getByTestId("source-path-link"));
    expect(openSourceLocation).toHaveBeenCalledWith({
      intent: "permanent",
      projectId: "p1",
      address: { kind: "display", path: "pkg/x.go" },
      line: 4,
    });
    expect(screen.getByTestId("source-path-link").hasAttribute("data-tip")).toBe(false);
  });

  it("only offers its label as a tooltip when a truncated label is clipped", () => {
    render(() => (
      <SourcePathLink projectId="p1" path="pkg/long-name.go" truncate />
    ));
    const link = screen.getByTestId("source-path-link");
    expect(link.getAttribute("data-tip")).toBe("pkg/long-name.go");
    expect(link.hasAttribute("data-tip-when-clipped")).toBe(true);
  });

  it("stamps provenance data attrs for selection walks", () => {
    render(() => (
      <SourcePathLink
        projectId="p1"
        path="pkg/x.go"
        line={4}
        rootRefs={[{ id: "root-1", path: "/proj" }]}
      />
    ));
    const el = screen.getByTestId("source-path-link");
    expect(el.getAttribute("data-project-id")).toBe("p1");
    expect(el.getAttribute("data-den-source-path")).toBe("pkg/x.go");
    expect(el.getAttribute("data-den-source-line")).toBe("4");
    expect(el.getAttribute("data-root-id")).toBe("root-1");
  });

  it("renders handle-only as non-button text", () => {
    render(() => <SourcePathLink projectId="p1" handle="h#1" />);
    expect(screen.queryByTestId("source-path-link")).toBeNull();
    expect(screen.getByText("h#1")).toBeTruthy();
  });

  it("renders openable=true path as a link and opens on click", async () => {
    render(() => (
      <SourcePathLink projectId="p1" path="pkg/x.go" line={4} openable={true} />
    ));
    fireEvent.click(screen.getByTestId("source-path-link"));
    expect(openSourceLocation).toHaveBeenCalledWith({
      intent: "permanent",
      projectId: "p1",
      address: { kind: "display", path: "pkg/x.go" },
      line: 4,
    });
  });

  it("renders openable=false (directory) as plain text, not a link", () => {
    render(() => (
      <SourcePathLink projectId="p1" path="pkg/sub" line={4} openable={false} />
    ));
    expect(screen.queryByTestId("source-path-link")).toBeNull();
    expect(screen.getByText("pkg/sub:4")).toBeTruthy();
  });

  it("ignores a slower legacy-activity link resolution when another link was clicked afterwards", async () => {
    let resolveFirst!: (value: { entries: { name: string; kind: "file" }[] }) => void;
    const firstPromise = new Promise<{ entries: { name: string; kind: "file" }[] }>((resolve) => {
      resolveFirst = resolve;
    });
    browseProjectSource
      .mockReturnValueOnce(firstPromise)
      .mockResolvedValueOnce({ entries: [] });

    render(() => (
      <>
        <SourcePathLink
          projectId="p1"
          path="first.ts"
          label="Link A"
          legacyActivity
          rootRefs={[
            { id: "r1", path: "/repo-a" },
            { id: "r2", path: "/repo-b" },
          ]}
        />
        <SourcePathLink
          projectId="p1"
          path="second.ts"
          label="Link B"
          rootId="r1"
          rootRefs={[
            { id: "r1", path: "/repo-a" },
            { id: "r2", path: "/repo-b" },
          ]}
        />
      </>
    ));

    fireEvent.click(screen.getByText("Link A"));
    fireEvent.click(screen.getByText("Link B"));
    await vi.waitFor(() => expect(openSourceLocation).toHaveBeenCalledTimes(1));
    expect(openSourceLocation).toHaveBeenCalledWith(
      expect.objectContaining({ address: { kind: "exact", rootId: "r1", path: "second.ts" } }),
    );

    resolveFirst({ entries: [{ name: "first.ts", kind: "file" }] });
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();

    expect(openSourceLocation).toHaveBeenCalledTimes(1);
  });

  it("does not offer main-copy reveal or open-in-editor in context menu for a non-main worktree link", async () => {
    render(() => (
      <SourcePathLink
        projectId="p1"
        path="src/app.ts"
        worktreeId="wt-feature"
        rootRefs={[{ id: "r1", path: "/repo" }]}
      />
    ));
    fireEvent.contextMenu(screen.getByTestId("source-path-link"));
    await vi.waitFor(() => expect(screen.queryByTestId("path-menu-open")).toBeTruthy());
    expect(screen.queryByTestId("path-menu-reveal-tree")).toBeNull();
    expect(screen.queryByTestId("path-menu-copy-path")?.getAttribute("aria-disabled")).toBe("true");
  });
});

describe("SourceUrlLink", () => {
  beforeEach(() => {
    confirmAndOpenExternalLink.mockReset();
    confirmAndOpenExternalLink.mockResolvedValue(true);
  });

  it("confirms then opens external URL", async () => {
    render(() => <SourceUrlLink url="https://example.com" />);
    fireEvent.click(screen.getByTestId("source-url-link"));
    expect(confirmAndOpenExternalLink).toHaveBeenCalledWith(
      "https://example.com",
    );
    expect(screen.getByTestId("source-url-link").hasAttribute("data-tip")).toBe(false);
  });

  it("keeps the full URL available when the visible label differs", () => {
    render(() => (
      <SourceUrlLink url="https://example.com/long" label="Example" />
    ));
    expect(screen.getByTestId("source-url-link").getAttribute("data-tip")).toBe(
      "https://example.com/long",
    );
  });

  it("renders invalid href as plain text", () => {
    render(() => <SourceUrlLink url="not-a-url" />);
    expect(screen.queryByTestId("source-url-link")).toBeNull();
    expect(screen.getByText("not-a-url")).toBeTruthy();
  });
});
