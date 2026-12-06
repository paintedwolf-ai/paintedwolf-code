import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { forgetLaunch, setLaunchRuntime, submitHomeLaunch, updateLaunch } from "../../home/launch/home-launches.ts";
import { resetHomeLaunchesForTest } from "../../test/home-launch-fixture.ts";
import { memoryHomeOutbox } from "../../home/launch/home-outbox-memory.ts";
import type { LaunchChip } from "../../home/launch/home-launch-model.ts";
import type { HomeLaunchController } from "../shell/home-launch-controller.ts";
import {
  pickNativeAttachmentFiles,
  shouldUseNativeFileAttachmentPicker,
} from "../../platform/files/native-file-attachments.ts";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import { LaunchConversation } from "./LaunchConversation.tsx";
import { PendingLaunches } from "./PendingLaunches.tsx";

vi.mock("../../platform/files/native-file-attachments.ts", () => ({
  pickNativeAttachmentFiles: vi.fn(),
  shouldUseNativeFileAttachmentPicker: vi.fn(),
}));

function controller(): HomeLaunchController {
  return {
    load: vi.fn(), restoredComposition: () => undefined, submit: vi.fn(), open: vi.fn(), stop: vi.fn(),
    discard: vi.fn(), retry: vi.fn(), retrySaving: vi.fn(), edit: vi.fn(), editOnHome: vi.fn(),
    startAgain: vi.fn(), replaceChip: vi.fn(), acceptChangedFile: vi.fn(), removeChip: vi.fn(),
    sendHere: vi.fn(), openChat: vi.fn(),
  } as unknown as HomeLaunchController;
}

function launch(chips: LaunchChip[] = []): string {
  return submitHomeLaunch(
    { text: "Build a tic tac game with AI I can beat", mode: "agent", chips, compositionId: "c", compositionRevision: 1 },
    () => undefined,
  );
}

beforeEach(() => {
  resetHomeLaunchesForTest(memoryHomeOutbox());
  vi.mocked(shouldUseNativeFileAttachmentPicker).mockReset().mockReturnValue(false);
  vi.mocked(pickNativeAttachmentFiles).mockReset();
});
afterEach(cleanup);

describe("LaunchConversation", () => {
  it("shows the idea as a pending row, takes focus and names the conversation", () => {
    const id = launch();
    render(() => <LaunchConversation launchId={id} controller={controller()} onOpenProviders={vi.fn()} />);
    const region = screen.getByRole("region", { name: "New chat" });
    expect(document.activeElement).toBe(region);
    const bubble = screen.getByTestId("pending-send-bubble");
    expect(bubble.textContent).toContain("Build a tic tac game with AI I can beat");
    expect(bubble.getAttribute("data-operation-id")).toBe(id);
  });

  it("keeps painting the idea after a handed-off launch is forgotten", () => {
    const id = launch();
    render(() => <LaunchConversation launchId={id} controller={controller()} onOpenProviders={vi.fn()} />);
    const bubble = screen.getByTestId("pending-send-bubble");
    flush(() => forgetLaunch(id));
    expect(screen.getByTestId("pending-send-bubble")).toBe(bubble);
    expect(bubble.textContent).toContain("Build a tic tac game with AI I can beat");
  });

  it("focuses on presentation and keeps the pending row mounted through status changes", () => {
    const id = launch();
    const [interactive, setInteractive] = createSignal(false);
    render(() => (
      <>
        <button>Outside</button>
        <ResidentPresenceProvider presence="active" interactive={interactive()}>
          <LaunchConversation launchId={id} controller={controller()} onOpenProviders={vi.fn()} />
        </ResidentPresenceProvider>
      </>
    ));
    const outside = screen.getByRole("button", { name: "Outside" });
    outside.focus();
    flush();
    expect(document.activeElement).toBe(outside);

    const bubble = screen.getByTestId("pending-send-bubble");
    setInteractive(true);
    flush();
    expect(document.activeElement).toBe(screen.getByRole("region", { name: "New chat" }));

    outside.focus();
    setLaunchRuntime(id, { slow: true, step: "attaching" });
    updateLaunch(id, (record) => ({ ...record, proposedText: "Updated idea" }));
    flush();
    expect(screen.getByRole("status").textContent).toBe("Attaching files…");
    expect(screen.getByTestId("pending-send-bubble")).toBe(bubble);
    expect(bubble.textContent).toContain("Updated idea");
    expect(bubble.getAttribute("data-operation-id")).toBe(id);
    expect(document.activeElement).toBe(outside);

    setLaunchRuntime(id, { blocker: { code: "engine_offline" } });
    flush();
    expect(screen.getByRole("status").textContent).toBe("");
    expect(screen.getByTestId("pending-send-bubble")).toBe(bubble);
  });

  it("routes each blocker's actions to the controller", () => {
    const id = launch();
    const actions = controller();
    const onOpenProviders = vi.fn();
    render(() => <LaunchConversation launchId={id} controller={actions} onOpenProviders={onOpenProviders} />);

    setLaunchRuntime(id, { blocker: { code: "engine_offline" } });
    flush();
    fireEvent.click(screen.getByTestId("launch-action-retry"));
    expect(actions.retry).toHaveBeenCalledWith(id);

    setLaunchRuntime(id, { blocker: { code: "provider", message: "No model is configured." } });
    flush();
    fireEvent.click(screen.getByTestId("launch-action-open_settings"));
    expect(onOpenProviders).toHaveBeenCalledOnce();

    setLaunchRuntime(id, { blocker: { code: "destination_changed" } });
    flush();
    fireEvent.click(screen.getByTestId("launch-action-send_here"));
    expect(actions.sendHere).toHaveBeenCalledWith(id);

    setLaunchRuntime(id, { blocker: { code: "stopped" } });
    flush();
    expect(screen.queryByTestId("launch-stop")).toBeNull();
    fireEvent.click(screen.getByTestId("launch-action-edit_on_home"));
    expect(actions.editOnHome).toHaveBeenCalledWith(id);
  });

  it("explains a failed save beside the idea with a retry", () => {
    const id = launch();
    const actions = controller();
    render(() => <LaunchConversation launchId={id} controller={actions} onOpenProviders={vi.fn()} />);
    setLaunchRuntime(id, { save: "failed", saveError: "The disk is full." });
    flush();
    expect(screen.getByTestId("launch-save-notice").textContent).toContain("The disk is full.");
    fireEvent.click(screen.getByTestId("launch-action-retry_saving"));
    expect(actions.retrySaving).toHaveBeenCalledWith(id);
  });

  it("marks only the chips that need a person and offers their remedies", () => {
    const missing: LaunchChip = { kind: "bytes", itemId: "missing", name: "notes.txt", mime: "text/plain", byteLength: 4, snapshot: "missing" };
    const fine: LaunchChip = { kind: "bytes", itemId: "fine", name: "shot.png", mime: "image/png", byteLength: 9, snapshot: "ready" };
    const id = launch([missing, fine]);
    const actions = controller();
    render(() => <LaunchConversation launchId={id} controller={actions} onOpenProviders={vi.fn()} />);
    const problems = screen.getAllByTestId("launch-chip-problem");
    expect(problems.map((row) => row.getAttribute("data-item-id"))).toEqual(["missing"]);
    expect(screen.getByTestId("pending-send-attachment-chips").textContent).toContain("shot.png");
    fireEvent.click(screen.getByTestId("launch-chip-remove"));
    expect(actions.removeChip).toHaveBeenCalledWith(id, "missing");
  });

  describe("replacing a missing attachment", () => {
    const missing: LaunchChip = {
      kind: "bytes", itemId: "missing", name: "notes.txt", mime: "text/plain", byteLength: 4, snapshot: "missing",
    };

    function renderReplacement() {
      const id = launch([missing]);
      const actions = controller();
      const view = render(() => (
        <LaunchConversation launchId={id} controller={actions} onOpenProviders={vi.fn()} />
      ));
      return { id, actions, view, chooseAgain: screen.getByRole("button", { name: "Choose again" }) };
    }

    it("replaces the intended chip through the native picker after a cancellation", async () => {
      const file = new File(["replacement"], "replacement.txt", { type: "text/plain" });
      vi.mocked(shouldUseNativeFileAttachmentPicker).mockReturnValue(true);
      const pick = vi.mocked(pickNativeAttachmentFiles).mockResolvedValueOnce(null).mockResolvedValueOnce([file]);
      const { id, actions, chooseAgain } = renderReplacement();

      fireEvent.click(chooseAgain);
      expect(pick).toHaveBeenCalledWith({ title: "Choose file", multiple: false });
      await pick.mock.results[0]?.value;
      expect(actions.replaceChip).not.toHaveBeenCalled();

      fireEvent.click(chooseAgain);
      await waitFor(() => expect(actions.replaceChip).toHaveBeenCalledWith(id, missing.itemId, file));
      expect(actions.replaceChip).toHaveBeenCalledOnce();
    });

    it.each([
      { rejection: new Error("Portal unavailable"), message: "Portal unavailable" },
      { rejection: "Permission denied", message: "Permission denied" },
      { rejection: null, message: "Could not open file chooser." },
    ])("announces $message and clears the error on retry", async ({ rejection, message }) => {
      vi.mocked(shouldUseNativeFileAttachmentPicker).mockReturnValue(true);
      vi.mocked(pickNativeAttachmentFiles).mockRejectedValueOnce(rejection).mockResolvedValueOnce(null);
      const { actions, chooseAgain } = renderReplacement();

      fireEvent.click(chooseAgain);
      await waitFor(() => expect(screen.getByTestId("launch-status").textContent).toBe(message));
      expect(actions.replaceChip).not.toHaveBeenCalled();

      fireEvent.click(chooseAgain);
      await waitFor(() => expect(screen.getByTestId("launch-status").textContent).toBe(""));
    });

    it("opens the browser file input when the native picker is unavailable", () => {
      const { id, actions, view, chooseAgain } = renderReplacement();
      const input = view.container.querySelector<HTMLInputElement>('input[type="file"]')!;
      const open = vi.spyOn(input, "click");
      const file = new File(["replacement"], "replacement.txt");

      fireEvent.click(chooseAgain);
      expect(open).toHaveBeenCalledOnce();
      expect(pickNativeAttachmentFiles).not.toHaveBeenCalled();
      fireEvent.change(input, { target: { files: [file] } });
      expect(actions.replaceChip).toHaveBeenCalledWith(id, missing.itemId, file);
    });
  });

  it("edits the unsent idea and stops it", () => {
    const id = launch();
    const actions = controller();
    render(() => <LaunchConversation launchId={id} controller={actions} onOpenProviders={vi.fn()} />);
    fireEvent.click(screen.getByTestId("launch-edit"));
    flush();
    fireEvent.input(screen.getByTestId("launch-edit-input"), { target: { value: "Build a chess game instead" } });
    fireEvent.click(screen.getByTestId("launch-edit-save"));
    expect(actions.edit).toHaveBeenCalledWith(id, "Build a chess game instead");
    flush();
    fireEvent.click(screen.getByTestId("launch-stop"));
    expect(actions.stop).toHaveBeenCalledWith(id);
  });

  it("shows a proposed edit in place of the original while its send is uncertain", () => {
    const id = launch();
    updateLaunch(id, (r) => ({ ...r, sendAttempted: true, proposedText: "Proposed wording" }));
    render(() => <LaunchConversation launchId={id} controller={controller()} onOpenProviders={vi.fn()} />);
    expect(screen.getByTestId("pending-send-bubble").textContent).toContain("Proposed wording");
  });
});

it("reopens pending ideas by their saved identity and shows each recovery state", () => {
  const onOpen = vi.fn();
  render(() => <PendingLaunches onOpen={onOpen} />);
  expect(screen.queryByTestId("pending-launches")).toBeNull();

  const first = launch();
  flush();
  expect(screen.getByText("1 idea is starting")).toBeTruthy();
  const second = submitHomeLaunch({
    text: "", mode: "ask", compositionId: "attachment-composition", compositionRevision: 1,
    chips: [{ kind: "bytes", itemId: "notes", name: "notes.txt", mime: "text/plain", byteLength: 8, snapshot: "ready" }],
  }, () => undefined);
  const third = submitHomeLaunch({
    text: "\n  Compare plans  \nNext line", mode: "ask", compositionId: "review-composition", compositionRevision: 1,
    chips: [],
  }, () => undefined);
  flush();
  expect(screen.getByText("3 ideas are starting")).toBeTruthy();

  setLaunchRuntime(first, { blocker: { code: "engine_offline" } });
  setLaunchRuntime(second, { blocker: { code: "stopped" } });
  setLaunchRuntime(third, { blocker: { code: "provider", message: "Choose a model" } });
  flush();

  fireEvent.click(screen.getByRole("button", { name: "notes.txt — Stopped" }));
  expect(onOpen).toHaveBeenCalledWith(second);
  expect(screen.getByRole("button", { name: /tic tac game.*Waiting for the engine/ })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Compare plans — Needs attention" })).toBeTruthy();
});

it("keeps the right recovery action for a blocked or deleted chat", () => {
  const id = launch();
  const actions = controller();
  render(() => <LaunchConversation launchId={id} controller={actions} onOpenProviders={vi.fn()} />);
  setLaunchRuntime(id, { blocker: { code: "host_outdated" } });
  flush();
  expect(screen.getByTestId("launch-action-copy").textContent).toBe("Copy idea");
  setLaunchRuntime(id, { blocker: { code: "host_failed", failure: "draft_workspace_occupied", resumable: false } });
  flush();
  fireEvent.click(screen.getByTestId("launch-action-start_again"));
  expect(actions.startAgain).toHaveBeenCalledWith(id);
  setLaunchRuntime(id, { blocker: { code: "host_failed", failure: "unknown", resumable: true } });
  flush();
  fireEvent.click(screen.getByTestId("launch-action-retry"));
  expect(actions.retry).toHaveBeenCalledWith(id);
  setLaunchRuntime(id, { blocker: { code: "chat_failed" } });
  flush();
  fireEvent.click(screen.getByTestId("launch-action-open_chat"));
  expect(actions.openChat).toHaveBeenCalledWith(id);
  setLaunchRuntime(id, { blocker: { code: "retired" } });
  flush();
  fireEvent.click(screen.getByTestId("launch-action-remove"));
  expect(actions.discard).toHaveBeenCalledWith(id);
});
