import { describe, expect, it, vi, beforeEach } from "vitest";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { SourcePathLink } from "./SourcePathLink.tsx";
import { SourceUrlLink } from "./SourceUrlLink.tsx";
import { createSignal, flush } from "solid-js";
import { NoticeReporterProvider } from "../../notices/notice-reporter.tsx";
import { SourceContextProvider } from "./annotations/source-context.ts";
import { LycaonApiError } from "../../api/http.ts";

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

  it("explains an outside-root path without making a host open request", () => {
    const reportError = vi.fn();
    render(() => <NoticeReporterProvider reporter={{ reportError, publish: vi.fn() }}>
      <SourcePathLink projectId="p1" path="/home/person/settings.json" rootRefs={[{ id: "root", path: "/repo" }]} />
    </NoticeReporterProvider>);
    fireEvent.click(screen.getByTestId("source-path-link"));
    expect(openSourceLocation).not.toHaveBeenCalled();
  });

  it("opens where its surface says: project, root and job come from the source context", () => {
    render(() => (
      <SourceContextProvider value={{ projectId: "ctx", rootRefs: [{ id: "r", path: "/repo" }], jobId: "job-1" }}>
        <SourcePathLink path="a.ts" />
      </SourceContextProvider>
    ));
    fireEvent.click(screen.getByTestId("source-path-link"));
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({ projectId: "ctx", rootId: "r", jobId: "job-1" }));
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
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({ path: "first.ts", rootId: "root-1", line: 12 }));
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
    expect(openSourceLocation).toHaveBeenLastCalledWith(expect.objectContaining({ rootId: "other", path: "second" }));
    fireEvent.contextMenu(link);
    flush();
    fireEvent.click(screen.getByTestId("path-menu-open"));
    expect(openSourceLocation).toHaveBeenLastCalledWith(expect.objectContaining({ rootId: "other", path: "second" }));
  });

  it("opens a root link as a folder with a root-bound destination", () => {
    render(() => <SourcePathLink projectId="p1" rootId="other" path="." rootRefs={[
      { id: "primary", path: "/repo", is_primary: true },
      { id: "other", path: "/elsewhere" },
    ]} />);
    fireEvent.click(screen.getByTestId("source-path-link"));
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({ path: ".", rootId: "other", entryKind: "folder" }));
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
    const reportError = vi.fn();
    render(() => <NoticeReporterProvider reporter={{ reportError, publish: vi.fn() }}>
      <SourcePathLink projectId="p1" path="@missing/file.ts" rootRefs={[{ id: "r", path: "/repo" }]} />
    </NoticeReporterProvider>);
    fireEvent.click(screen.getByTestId("source-path-link"));
    expect(openSourceLocation).not.toHaveBeenCalled();
    expect(reportError).toHaveBeenCalledOnce();
  });

  it("reveals an untyped directory through its context menu using the host kind", async () => {
    browseProjectSource.mockResolvedValue({ entries: [{ name: "folder", is_dir: true }] });
    render(() => <SourcePathLink projectId="p1" path="folder" entryKind="unknown" rootRefs={[{ id: "r", path: "/repo" }]} />);
    fireEvent.contextMenu(screen.getByTestId("source-path-link"));
    fireEvent.click(await screen.findByTestId("path-menu-reveal-tree"));
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({ path: "folder", rootId: "r", action: "reveal", entryKind: "folder" }));
  });

  it("reports an untyped path the host listing lacks instead of opening it", async () => {
    const reportError = vi.fn();
    browseProjectSource.mockResolvedValue({ entries: [] });
    openSourceLocation.mockResolvedValue({ status: "noop", reason: "missing" });
    render(() => <NoticeReporterProvider reporter={{ reportError, publish: vi.fn() }}>
      <SourcePathLink projectId="p1" path="docs.v2" entryKind="unknown" rootRefs={[{ id: "r", path: "/repo" }]} />
    </NoticeReporterProvider>);
    fireEvent.click(screen.getByTestId("source-path-link"));
    await vi.waitFor(() => expect(reportError).toHaveBeenCalledOnce());
    fireEvent.contextMenu(screen.getByTestId("source-path-link"));
    await vi.waitFor(() => expect(reportError).toHaveBeenCalledTimes(2));
    expect(screen.queryByTestId("path-menu-open")).toBeNull();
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
      path: "folder", rootId: "r", entryKind: "folder",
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
      path: "pkg/x.go",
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
      path: "pkg/x.go",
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
