import { render, fireEvent, screen, cleanup, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import type { RecoveryTarget } from "../../chat/recovery/session-recovery.ts";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  MessageActions,
  buildAssistantMessageActions,
  buildUserMessageActions,
} from "./MessageActions.tsx";
import { SessionRecoverDialog } from "./SessionRecoverDialog.tsx";

afterEach(cleanup);

describe("MessageActions", () => {
  it("renders one icon per provided handler, labelled for assistive tech", () => {
    render(() => (
      <MessageActions
        actions={buildUserMessageActions({
          onCopy: () => {},
          onEdit: () => {},
          onRewind: () => {},
        })}
      />
    ));
    expect(screen.getByTestId("message-actions").getAttribute("data-align")).toBe("end");
    for (const [testid, label] of [
      ["bubble-copy", "Copy"],
      ["user-bubble-edit", "Edit from here"],
      ["user-bubble-rewind", "Rewind to here"],
    ] as const) {
      const btn = screen.getByTestId(testid);
      expect(btn.getAttribute("aria-label")).toBe(label);
      expect(btn.hasAttribute("data-tip")).toBe(false);
    }
  });

  it("caps recovery chrome at three actions", () => {
    render(() => (
      <MessageActions
        actions={buildUserMessageActions({
          onCopy: () => {},
          onEdit: () => {},
          onRewind: () => {},
        })}
      />
    ));
    expect(
      screen.getByTestId("message-actions").querySelectorAll("button"),
    ).toHaveLength(3);
    expect(screen.queryByTestId("user-bubble-resend")).toBeNull();
  });

  it("fires each action from its own button", () => {
    const onCopy = vi.fn();
    const onEdit = vi.fn();
    const onRewind = vi.fn();
    render(() => (
      <MessageActions
        actions={buildUserMessageActions({ onCopy, onEdit, onRewind })}
      />
    ));
    fireEvent.click(screen.getByTestId("bubble-copy"));
    fireEvent.click(screen.getByTestId("user-bubble-edit"));
    fireEvent.click(screen.getByTestId("user-bubble-rewind"));
    expect(onCopy).toHaveBeenCalledTimes(1);
    expect(onEdit).toHaveBeenCalledTimes(1);
    expect(onRewind).toHaveBeenCalledTimes(1);
  });

  it("offers Copy with start alignment and relative time on an assistant row", () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(Date.parse("2026-09-12T18:00:00Z"));
    try {
      const { container } = render(() => (
        <MessageActions
          align="start"
          ts="2026-09-12T17:54:00Z"
          actions={buildAssistantMessageActions({ onCopy: () => {} })}
        />
      ));
      const toolbar = screen.getByTestId("message-actions");
      expect(toolbar.getAttribute("data-align")).toBe("start");
      expect(toolbar.classList.contains("den-msg-actions--start")).toBe(true);
      expect(screen.getByTestId("message-time").textContent).toBe("6m ago");
      expect(container.querySelector(".den-msg-actions__sep")).not.toBeNull();
      expect(screen.getByTestId("bubble-copy")).toBeTruthy();
      expect(screen.queryByTestId("user-bubble-rewind")).toBeNull();
      expect(screen.queryByTestId("user-bubble-edit")).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it("formats historical stamps older than an hour without subscribing to the minute clock", () => {
    vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout"] });
    vi.setSystemTime(Date.parse("2026-09-12T18:00:00Z"));
    const setTimeoutSpy = vi.spyOn(globalThis, "setTimeout");
    try {
      render(() => (
        <MessageActions
          align="start"
          ts="2026-09-12T15:00:00Z"
          actions={buildAssistantMessageActions({ onCopy: () => {} })}
        />
      ));
      expect(screen.getByTestId("message-time").textContent).not.toContain("ago");
      expect(setTimeoutSpy).not.toHaveBeenCalled();
    } finally {
      setTimeoutSpy.mockRestore();
      vi.useRealTimers();
    }
  });

  it("omits the timestamp and separator when ts is invalid", () => {
    const { container } = render(() => (
      <MessageActions
        ts="not-a-timestamp"
        actions={buildAssistantMessageActions({ onCopy: () => {} })}
      />
    ));
    expect(screen.queryByTestId("message-time")).toBeNull();
    expect(container.querySelector(".den-msg-actions__sep")).toBeNull();
    expect(screen.getByTestId("bubble-copy")).toBeTruthy();
  });

  it("renders nothing when neither actions nor a valid timestamp are present", () => {
    render(() => <MessageActions ts="not-a-timestamp" actions={[]} />);
    expect(screen.queryByTestId("message-actions")).toBeNull();
  });

  it("walks the toolbar with arrow keys, wrapping at the ends", () => {
    render(() => (
      <MessageActions
        actions={buildUserMessageActions({
          onCopy: () => {},
          onEdit: () => {},
          onRewind: () => {},
        })}
      />
    ));
    const copy = screen.getByTestId("bubble-copy");
    const edit = screen.getByTestId("user-bubble-edit");
    const rewind = screen.getByTestId("user-bubble-rewind");
    copy.focus();
    fireEvent.keyDown(copy, { key: "ArrowRight" });
    expect(document.activeElement).toBe(edit);
    fireEvent.keyDown(edit, { key: "ArrowRight" });
    expect(document.activeElement).toBe(rewind);
    fireEvent.keyDown(rewind, { key: "ArrowRight" });
    expect(document.activeElement).toBe(copy);
    fireEvent.keyDown(copy, { key: "ArrowLeft" });
    expect(document.activeElement).toBe(rewind);
  });

  it("flashes Copied on the copy button, resets on re-click or identity change, and reverts", () => {
    vi.useFakeTimers();
    try {
      const [id, setId] = createSignal("copy");
      const { unmount } = render(() => (
        <MessageActions
          actions={[
            {
              ...buildAssistantMessageActions({ onCopy: () => {} })[0]!,
              id: id(),
            },
          ]}
        />
      ));
      const btn = screen.getByTestId("bubble-copy");
      flush(() => fireEvent.click(btn));
      expect(btn.getAttribute("aria-label")).toBe("Copied");
      flush(() => fireEvent.click(btn));
      flush(() => vi.advanceTimersByTime(1500));
      expect(btn.getAttribute("aria-label")).toBe("Copy");

      flush(() => fireEvent.click(btn));
      expect(btn.getAttribute("aria-label")).toBe("Copied");
      flush(() => setId("copy-next"));
      expect(btn.getAttribute("aria-label")).toBe("Copy");

      flush(() => fireEvent.click(btn));
      unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it("leaves every action available unless recovery is held", () => {
    render(() => (
      <MessageActions
        actions={buildUserMessageActions({
          onCopy: () => {},
          onEdit: () => {},
          onRewind: () => {},
        })}
      />
    ));
    for (const testid of ["bubble-copy", "user-bubble-edit", "user-bubble-rewind"]) {
      const button = screen.getByTestId(testid) as HTMLButtonElement;
      expect(button.disabled).toBe(false);
      expect(button.hasAttribute("aria-disabled")).toBe(false);
    }
  });

  it("holds edit and rewind in place during a turn while Copy keeps working", () => {
    const onCopy = vi.fn();
    const onEdit = vi.fn();
    const onRewind = vi.fn();
    const [held, setHeld] = createSignal(true);
    render(() => (
      <MessageActions
        actions={buildUserMessageActions({
          onCopy,
          onEdit,
          onRewind,
          recoveryHeld: held(),
        })}
      />
    ));
    const toolbar = screen.getByTestId("message-actions");
    const edit = screen.getByTestId("user-bubble-edit");
    const rewind = screen.getByTestId("user-bubble-rewind");
    // Held actions stay mounted, so the row keeps one height through the turn.
    expect(toolbar.querySelectorAll("button")).toHaveLength(3);
    expect(edit.getAttribute("aria-disabled")).toBe("true");
    expect(rewind.getAttribute("aria-disabled")).toBe("true");
    expect(edit.getAttribute("aria-label")).toBe("Edit from here");

    fireEvent.click(edit);
    fireEvent.click(rewind);
    fireEvent.click(screen.getByTestId("bubble-copy"));
    expect(onEdit).not.toHaveBeenCalled();
    expect(onRewind).not.toHaveBeenCalled();
    expect(onCopy).toHaveBeenCalledOnce();

    flush(() => setHeld(false));
    expect(toolbar.querySelectorAll("button")).toHaveLength(3);
    expect(edit.hasAttribute("aria-disabled")).toBe(false);
    fireEvent.click(rewind);
    expect(onRewind).toHaveBeenCalledOnce();
  });
});

describe("SessionRecoverDialog", () => {
  it("names the action it is about to take", () => {
    const validPreview = { plan_digest: "reviewed", files: [], issues: [], truncated_message_count: 2 };
    const onEditConfirm = vi.fn();
    const onRewindConfirm = vi.fn();

    const { unmount } = render(() => (
      <SessionRecoverDialog
        target={{ operationId: "operation-1", action: "edit", messageId: "u1", text: "x" }}
        preview={validPreview}
        onConfirm={onEditConfirm}
        onCancel={() => {}}
      />
    ));
    const editDialog = screen.getByRole("dialog", { name: "Edit this ask?" });
    expect(editDialog.textContent).toContain("composer");
    const editConfirm = screen.getByRole("button", { name: "Edit" });
    expect(editConfirm).toBe(screen.getByTestId("session-recover-confirm"));
    expect(screen.queryByRole("button", { name: "Rewind" })).toBeNull();
    fireEvent.click(editConfirm);
    expect(onEditConfirm).toHaveBeenCalledOnce();
    expect(onRewindConfirm).not.toHaveBeenCalled();
    unmount();

    render(() => (
      <SessionRecoverDialog
        target={{ operationId: "operation-2", action: "rewind", messageId: "u1", text: "x" }}
        preview={validPreview}
        onConfirm={onRewindConfirm}
        onCancel={() => {}}
      />
    ));
    const rewindDialog = screen.getByRole("dialog", { name: "Rewind from here?" });
    expect(rewindDialog.textContent).toContain("composer");
    const rewindConfirm = screen.getByRole("button", { name: "Rewind" });
    expect(rewindConfirm).toBe(screen.getByTestId("session-recover-confirm"));
    expect(screen.queryByRole("button", { name: "Edit" })).toBeNull();
    fireEvent.click(rewindConfirm);
    expect(onRewindConfirm).toHaveBeenCalledOnce();
    expect(onEditConfirm).toHaveBeenCalledOnce();
  });

  it("blocks confirmation while a turn is live", () => {
    const validPreview = { plan_digest: "reviewed", files: [], issues: [], truncated_message_count: 2 };
    const blockedConfirm = vi.fn();
    const { unmount } = render(() => (
      <SessionRecoverDialog
        target={{ operationId: "operation-1", action: "rewind", messageId: "u1", text: "x" }}
        preview={validPreview}
        stopsLive
        onConfirm={blockedConfirm}
        onCancel={() => {}}
      />
    ));
    expect(screen.getByTestId("session-recover-dialog").textContent).toContain(
      "Wait for the current response to finish.",
    );
    const blockedBtn = screen.getByTestId("session-recover-confirm") as HTMLButtonElement;
    expect(blockedBtn.disabled).toBe(true);
    fireEvent.click(blockedBtn);
    expect(blockedConfirm).not.toHaveBeenCalled();
    unmount();

    const allowedConfirm = vi.fn();
    render(() => (
      <SessionRecoverDialog
        target={{ operationId: "operation-1", action: "rewind", messageId: "u1", text: "x" }}
        preview={validPreview}
        onConfirm={allowedConfirm}
        onCancel={() => {}}
      />
    ));
    expect(screen.getByTestId("session-recover-dialog").textContent).not.toContain(
      "stops first",
    );
    const allowedBtn = screen.getByTestId("session-recover-confirm") as HTMLButtonElement;
    expect(allowedBtn.disabled).toBe(false);
    fireEvent.click(allowedBtn);
    expect(allowedConfirm).toHaveBeenCalledOnce();
  });

  it("offers no file-vs-chat chooser and no don't-ask-again", () => {
    render(() => (
      <SessionRecoverDialog
        target={{ operationId: "operation-1", action: "rewind", messageId: "u1", text: "x" }}
        onConfirm={() => {}}
        onCancel={() => {}}
      />
    ));
    const dialog = screen.getByTestId("session-recover-dialog");
    expect(dialog.querySelectorAll("input[type=radio], input[type=checkbox]").length).toBe(0);
  });

  it("locks both buttons while working", () => {
    render(() => (
      <SessionRecoverDialog
        target={{ operationId: "operation-1", action: "rewind", messageId: "u1", text: "x" }}
        busy
        onConfirm={() => {}}
        onCancel={() => {}}
      />
    ));
    expect((screen.getByTestId("session-recover-cancel") as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByTestId("session-recover-confirm") as HTMLButtonElement).disabled).toBe(true);
  });

  it("keeps the dialog open and shows the host error on failure", () => {
    render(() => (
      <SessionRecoverDialog
        target={{ operationId: "operation-1", action: "rewind", messageId: "u1", text: "x" }}
        error="Still working"
        onConfirm={() => {}}
        onCancel={() => {}}
      />
    ));
    expect(screen.getByTestId("session-recover-error").textContent).toContain("Still working");
  });

  it("takes focus on open and returns it to the opener on cancel", async () => {
    const opener = document.createElement("button");
    opener.textContent = "Edit";
    document.body.appendChild(opener);
    opener.focus();
    expect(document.activeElement).toBe(opener);

    const [target, setTarget] = createSignal<RecoveryTarget | null>({
      operationId: "operation-1",
      action: "rewind",
      messageId: "u1",
      text: "x",
    });
    render(() => (
      <SessionRecoverDialog
        target={target()}
        onConfirm={() => {}}
        onCancel={() => setTarget(null)}
      />
    ));
    await waitFor(() =>
      expect(
        screen.getByTestId("session-recover-dialog").contains(document.activeElement),
      ).toBe(true),
    );

    fireEvent.click(screen.getByTestId("session-recover-cancel"));
    await waitFor(() => expect(document.activeElement).toBe(opener));
    opener.remove();
  });

  it("requires a complete conflict-free host preview", () => {
    const [preview, setPreview] = createSignal<{
      plan_digest: string;
      files: never[];
      issues: Array<{ root_id: string; path: string; code: string }>;
      truncated_message_count: number;
    }>({ plan_digest: "", files: [], issues: [], truncated_message_count: 2 });
    const confirm = vi.fn();
    render(() => <SessionRecoverDialog
      target={{ operationId: "operation-1", action: "rewind", messageId: "u1", text: "x" }}
      preview={preview()} onConfirm={confirm} onCancel={() => {}}
    />);
    const button = screen.getByTestId("session-recover-confirm") as HTMLButtonElement;
    // Blank plan_digest alone blocks confirmation even when issues is empty.
    expect(button.disabled).toBe(true);
    fireEvent.click(button);
    expect(confirm).not.toHaveBeenCalled();

    // Non-empty issues alone blocks confirmation even when plan_digest is present.
    flush(() => setPreview({
      plan_digest: "reviewed",
      files: [],
      issues: [{ root_id: "root", path: "a.txt", code: "working_file_changed" }],
      truncated_message_count: 2,
    }));
    expect(button.disabled).toBe(true);
    fireEvent.click(button);
    expect(confirm).not.toHaveBeenCalled();

    // Both present and conflict-free enables confirmation.
    flush(() => setPreview({ plan_digest: "reviewed", files: [], issues: [], truncated_message_count: 2 }));
    expect(button.disabled).toBe(false);
    fireEvent.click(button);
    expect(confirm).toHaveBeenCalledOnce();
  });

  it("renders nothing without a target", () => {
    render(() => (
      <SessionRecoverDialog target={null} onConfirm={() => {}} onCancel={() => {}} />
    ));
    expect(screen.queryByTestId("session-recover-dialog")).toBeNull();
  });

  it("offers Continue instead of Retry restore when committed restoration has only unrestorable parts", () => {
    render(() => (
      <SessionRecoverDialog
        target={{ operationId: "operation-1", action: "rewind", messageId: "u1", text: "x" }}
        committed
        continueOnly
        error="The rewind completed, but 1 attachment could not be restored."
        onConfirm={() => {}}
        onCancel={() => {}}
      />
    ));
    const button = screen.getByTestId("session-recover-confirm") as HTMLButtonElement;
    expect(button.disabled).toBe(false);
    expect(button.textContent?.trim()).toBe("Continue");
  });

  it("warns when unsent composer text or files will be replaced", () => {
    render(() => (
      <SessionRecoverDialog
        target={{ operationId: "operation-1", action: "rewind", messageId: "u1", text: "x" }}
        replacesUnsentComposer
        onConfirm={() => {}}
        onCancel={() => {}}
      />
    ));
    expect(screen.getByTestId("session-recover-unsent-warning").textContent).toContain(
      "Unsent text or files in the composer will be replaced.",
    );
  });

  it("enables confirm without a preview when replaying a pending rewind", () => {
    render(() => (
      <SessionRecoverDialog
        target={{ operationId: "operation-1", action: "rewind", messageId: "u1", text: "x" }}
        preview={null}
        canReplay
        error="network error"
        onConfirm={() => {}}
        onCancel={() => {}}
      />
    ));
    const button = screen.getByTestId("session-recover-confirm") as HTMLButtonElement;
    expect(button.disabled).toBe(false);
  });

  it("shows Close and an explicit Discard button with loss copy when discarding an unfinished rewind", () => {
    const onCancel = vi.fn();
    const onDiscard = vi.fn();
    render(() => (
      <SessionRecoverDialog
        target={{ operationId: "operation-1", action: "rewind", messageId: "u1", text: "x" }}
        committed
        canDiscard
        onDiscard={onDiscard}
        error="transcript failed"
        onConfirm={() => {}}
        onCancel={onCancel}
      />
    ));
    expect(screen.getByTestId("session-recover-cancel").textContent?.trim()).toBe("Close");
    const discard = screen.getByTestId("session-recover-discard") as HTMLButtonElement;
    expect(discard.disabled).toBe(false);
    expect(screen.getByTestId("session-recover-dialog").textContent).toContain("will not be restored");
    fireEvent.click(discard);
    expect(onDiscard).toHaveBeenCalledOnce();
    expect(onCancel).not.toHaveBeenCalled();
  });

  it("hides Discard while running but keeps Close enabled", () => {
    const onCancel = vi.fn();
    const onDiscard = vi.fn();
    render(() => (
      <SessionRecoverDialog
        target={{ operationId: "operation-1", action: "rewind", messageId: "u1", text: "x" }}
        busy
        canDiscard
        canClose
        onDiscard={onDiscard}
        onConfirm={() => {}}
        onCancel={onCancel}
      />
    ));
    expect(screen.queryByTestId("session-recover-discard")).toBeNull();
    const closeBtn = screen.getByTestId("session-recover-cancel") as HTMLButtonElement;
    expect(closeBtn.disabled).toBe(false);
    expect(closeBtn.textContent?.trim()).toBe("Close");
    fireEvent.click(closeBtn);
    expect(onCancel).toHaveBeenCalledOnce();
  });

  it("offers Reload chat instead of Rewind when an unfinished rewind expired after reload", () => {
    const onConfirm = vi.fn();
    render(() => (
      <SessionRecoverDialog
        target={{ operationId: "operation-1", action: "rewind", messageId: "u1", text: "" }}
        expired
        canDiscard
        canClose
        onDiscard={() => {}}
        onRefresh={() => {}}
        error="This rewind is older than 24 hours and may have already completed on the host."
        onConfirm={onConfirm}
        onCancel={() => {}}
      />
    ));
    const button = screen.getByTestId("session-recover-confirm") as HTMLButtonElement;
    expect(button.disabled).toBe(false);
    expect(button.textContent?.trim()).toBe("Reload chat");
    expect(screen.queryByText("Refresh preview")).toBeNull();
    fireEvent.click(button);
    expect(onConfirm).toHaveBeenCalledOnce();
  });
});
