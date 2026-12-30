// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";
import { createShellPeerWindows } from "./shell-peer-windows.ts";

const openItemWindow = vi.hoisted(() => vi.fn(async () => undefined));
vi.mock("../../platform/windows/item-windows.ts", async (original) => ({
  ...(await original<typeof import("../../platform/windows/item-windows.ts")>()),
  openItemWindow,
  itemWindowViews: () => [],
}));
vi.mock("../../files/components/project-files-open.ts", () => ({ openSourceInFilesStage: vi.fn() }));

type Dependencies = Parameters<typeof createShellPeerWindows>[0];

function mount(itemSubject: Dependencies["itemSubject"], initiallyRegistered = true) {
  const [registered, setRegistered] = createSignal(initiallyRegistered);
  const shell = { state: { activeProjectId: "project" }, beginStageSwitch: vi.fn() };
  const openStage = vi.fn();
  const project = (id: string) => ({ id, name: "Garden", roots: [{ id: "root", path: "/repo", label: "repo" }] });
  const peers = createRoot((dispose) => {
    onTestFinished(dispose);
    return createShellPeerWindows({
      shell, appStore: { state: { sidecarStatus: "connected", currentSession: null } },
      projects: { byId: (id: string) => registered() ? project(id) : undefined }, activeProjectId: () => "project", activeProject: () => project("project"),
      stageAvailable: () => true, projectSessions: { state: { rows: [] } }, activeChat: () => null,
      itemSubject, stageColumnStageId: () => null, placeableStageId: () => null, splitLive: () => false, openStage,
    } as unknown as Dependencies);
  });
  flush();
  return { peers, shell, openStage, setRegistered };
}

describe("shell peer windows", () => {
  beforeEach(() => vi.clearAllMocks());

  it("opens a Context stage as its own addressed window", async () => {
    const { peers } = mount(null);
    await peers.detachStageToWindow("files");
    expect(openItemWindow).toHaveBeenCalledWith(expect.objectContaining({ kind: "context", projectId: "project", stageId: "files" }));
  });

  it("binds a pulled-off file's project before mounting its Files stage", async () => {
    const { shell, openStage } = mount({ kind: "file", projectId: "elsewhere", rootId: "root", path: "notes.md" } as Dependencies["itemSubject"]);
    await vi.waitFor(() => expect(openStage).toHaveBeenCalledWith("files"));
    expect(shell.beginStageSwitch).toHaveBeenCalledWith({ projectId: "elsewhere", kind: "cross-project" });
    expect(shell.beginStageSwitch.mock.invocationCallOrder[0]).toBeLessThan(openStage.mock.invocationCallOrder[0]!);
  });

  it("waits for the peer project before opening its Context once", () => {
    const { shell, openStage, setRegistered } = mount({
      kind: "context", projectId: "elsewhere", stageId: "running",
    } as Dependencies["itemSubject"], false);
    expect(openStage).not.toHaveBeenCalled();
    flush(() => setRegistered(true));
    expect(shell.beginStageSwitch).toHaveBeenCalledWith({ projectId: "elsewhere", kind: "cross-project" });
    expect(openStage).toHaveBeenCalledExactlyOnceWith("running");
    flush(() => setRegistered(false));
    flush(() => setRegistered(true));
    expect(openStage).toHaveBeenCalledTimes(1);
  });

  it("refuses worker buffers and preserves main checkout branchId in peer file subjects", async () => {
    const { openFilesBuffer } = await import("../../files/documents/project-files-buffer-lifecycle.ts");
    const { setFilesActiveBuffer } = await import("../../files/documents/project-files-buffers.ts");
    const { peers } = mount(null);
    const mainKey = openFilesBuffer("project", { rootId: "root", rootLabel: "repo", path: "main.ts", branchId: "", intent: "permanent" });
    setFilesActiveBuffer("project", mainKey);
    await expect(peers.openFileInNewWindow(mainKey)).resolves.toBeUndefined();
    expect(openItemWindow).toHaveBeenCalledWith(expect.objectContaining({
      kind: "file",
      projectId: "project",
      rootId: "root",
      path: "main.ts",
      branchId: "",
    }));
    const workerKey = openFilesBuffer("project", {
      rootId: "root",
      rootLabel: "repo",
      path: "main.ts",
      jobId: "job-1",
      workspaceKey: "ws-worker",
      intent: "permanent",
    });
    setFilesActiveBuffer("project", workerKey);
    await expect(peers.openFileInNewWindow(workerKey)).rejects.toThrow(/Worker overlay/);
  });
});
