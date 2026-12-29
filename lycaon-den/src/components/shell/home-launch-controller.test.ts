import { createRoot } from "solid-js";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { configureLaunchDriver, driveLaunch, haltLaunch, wakeLaunch } from "../../home/launch/home-launch-driver.ts";
import { applyHostState, homeLaunches, readLaunchBytes, updateLaunch, waitForHomeSubmission } from "../../home/launch/home-launches.ts";
import { resetHomeLaunchesForTest } from "../../test/home-launch-fixture.ts";
import { memoryHomeOutbox } from "../../home/launch/home-outbox-memory.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { createShellStore } from "../../store/shell-store.ts";
import type { HomeStart } from "../../api/types.ts";
import { createHomeLaunchController } from "./home-launch-controller.ts";

vi.mock("../../home/launch/home-launch-driver.ts", () => ({
  configureLaunchDriver: vi.fn(), driveLaunch: vi.fn(), haltLaunch: vi.fn(), wakeLaunch: vi.fn(),
}));
vi.mock("../../platform/connection/app-connection.ts", () => ({ getLycaonClient: () => null }));

const draft = {
  compositionId: "idea",
  compositionRevision: 1,
  text: "Review the changes",
  mode: "agent" as const,
  attachments: [],
};

let dispose: () => void;
function fixture() {
  return createRoot((end) => {
    dispose = end;
    const shell = createShellStore("connected");
    const showProjects = vi.fn();
    const resumeSession = vi.fn(async () => {});
    const controller = createHomeLaunchController({
      shell, appStore: createAppStore(), recents: createRecentsStore(), showProjects, resumeSession,
    });
    return { shell, controller, showProjects, resumeSession };
  });
}

beforeEach(() => {
  vi.clearAllMocks();
  resetHomeLaunchesForTest(memoryHomeOutbox());
});
afterEach(() => dispose());

it("opens and stops a pending launch, then restores its proposed edit to Home", async () => {
  const { controller, shell, showProjects } = fixture();
  const id = controller.submit(draft);
  expect(shell.state.launch?.launchId).toBe(id);
  expect(showProjects).toHaveBeenCalledOnce();
  await waitForHomeSubmission(id);
  await vi.waitFor(() => expect(driveLaunch).toHaveBeenCalledWith(id));

  controller.open(id);
  expect(wakeLaunch).toHaveBeenCalledWith(id);
  controller.edit(id, "Edited before sending");
  expect(homeLaunches.record(id)?.text).toBe("Edited before sending");
  controller.stop(id);
  expect(homeLaunches.record(id)?.intent).toBe("stop");
  expect(haltLaunch).toHaveBeenCalledWith(id);

  updateLaunch(id, (record) => ({ ...record, sendAttempted: true }));
  controller.edit(id, "Edited while admission is uncertain");
  expect(homeLaunches.record(id)?.proposedText).toBe("Edited while admission is uncertain");
  controller.editOnHome(id);
  await vi.waitFor(() => {
    expect(controller.restoredComposition()?.text).toBe("Edited while admission is uncertain");
    expect(homeLaunches.record(id)).toBeUndefined();
    expect(shell.state.launch).toBeNull();
  });
});

it("binds the shown launch to its chat at handoff, and only the shown one", async () => {
  const { controller, shell, resumeSession } = fixture();
  const handoff = vi.mocked(configureLaunchDriver).mock.calls[0]![0].handoff;
  const chat = { projectId: "p", sessionId: "s" };
  const shown = controller.submit(draft);
  await waitForHomeSubmission(shown);
  shell.openLaunch(shown);
  handoff(shown, chat);
  expect(shell.state.launch).toEqual({ launchId: shown, bound: chat });
  expect(resumeSession).toHaveBeenCalledWith(expect.objectContaining(chat));

  const left = controller.submit({ ...draft, compositionId: "left" });
  await waitForHomeSubmission(left);
  shell.clearToHome();
  handoff(left, { projectId: "p", sessionId: "s2" });
  expect(shell.state.launch).toBeNull();
  expect(resumeSession).toHaveBeenCalledOnce();
});

it("replaces attachments and opens the exact chat already bound by the host", async () => {
  const { controller, shell, resumeSession } = fixture();
  const id = controller.submit(draft);
  await waitForHomeSubmission(id);
  updateLaunch(id, (record) => ({
    ...record, chips: [{ kind: "reject", itemId: "old", name: "missing.txt", reason: "Missing" }],
  }));
  controller.replaceChip(id, "old", new File(["abcd"], "new.txt", { type: "text/plain" }));
  const chip = homeLaunches.record(id)?.chips[0];
  expect(chip).toMatchObject({ kind: "bytes", name: "new.txt", byteLength: 4 });
  await vi.waitFor(async () => expect((await readLaunchBytes(chip!.itemId))?.size).toBe(4));
  controller.removeChip(id, chip!.itemId);
  expect(homeLaunches.record(id)?.chips).toEqual([]);

  controller.sendHere(id);
  expect(homeLaunches.record(id)?.destinationAccepted).toBe(true);
  controller.openChat(id);
  expect(resumeSession).not.toHaveBeenCalled();
  applyHostState(id, {
    launch_id: id, phase: "session_bound", revision: 2, project_id: "p", session_id: "s",
    first_prompt: { operation_id: id, admitted: false },
  } as HomeStart);
  controller.openChat(id);
  expect(resumeSession).toHaveBeenCalledWith(expect.objectContaining({ projectId: "p", sessionId: "s" }));
  expect(homeLaunches.record(id)).toBeUndefined();
  expect(shell.state.launch?.launchId).toBe(id);
});

it("restores a foreground launch and gives a bound idea a new ID when sent again", async () => {
  const outbox = memoryHomeOutbox({
    format: 1, revision: 2, foregroundLaunchId: "previous",
    composition: { id: "composition", revision: 3, text: "Still editing", chips: [], updatedAt: 1 },
    launches: [{
      launchId: "previous", localRevision: 1, createdAt: 1,
      compositionId: "submitted", compositionRevision: 1, text: "Already bound",
      mode: "agent", chips: [], intent: "send", promptOperationId: "previous",
    }],
  });
  resetHomeLaunchesForTest(outbox);
  const { controller, shell } = fixture();
  await controller.load();
  expect(controller.restoredComposition()?.text).toBe("Still editing");
  expect(shell.state.launch?.launchId).toBe("previous");
  expect(driveLaunch).toHaveBeenCalledWith("previous");

  applyHostState("previous", {
    launch_id: "previous", phase: "session_bound", revision: 2, project_id: "p", session_id: "s",
    first_prompt: { operation_id: "previous", admitted: false },
  } as HomeStart);
  controller.sendHere("previous");
  const next = shell.state.launch?.launchId;
  expect(next).toBeTruthy();
  expect(next).not.toBe("previous");
  expect(homeLaunches.record("previous")).toBeUndefined();
  expect(homeLaunches.record(next!)?.text).toBe("Already bound");
  await vi.waitFor(() => expect(driveLaunch).toHaveBeenCalledWith(next));
});
