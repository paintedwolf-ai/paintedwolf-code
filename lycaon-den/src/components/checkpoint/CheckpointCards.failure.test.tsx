import { flush } from "solid-js";
import { expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { LycaonApiError } from "../../api/http.ts";
import { NoticeReporterProvider } from "../../notices/notice-reporter.tsx";
import { createAppStore } from "../../store/app-state.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { stubClient } from "../../test/client-fixture.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { PendingCheckpoint } from "../../chat/checkpoint/checkpoint-model.ts";
import { checkpoint, contentCheckpoint } from "./approval-card-test-fixtures.ts";
import { CheckpointCards } from "./CheckpointCards.tsx";

function mountCards(cards: PendingCheckpoint[], client: LycaonClient) {
  const appStore = createAppStore();
  appStore.actions.setCurrentSession({
    mode: "agent" as const,
    started: true,
    root_session_id: "session-1",
    id: "session-1", project_id: "project", owner_person_id: "person",
    workspace_path: "/fixture", posture: "build", status: "busy",
    created_at: "t", activity_at: "t", updated_at: "t",
  });
  appStore.actions.setPendingCheckpoints("session-1", appStore.state.sessionViewEpoch, appStore.state.checkpointEventEpoch, cards);
  const projects = mockProjectsStore([{ id: "project", roots: [{ id: "root", path: "/fixture", is_primary: true }] }] as never);
  render(() => (
    <NoticeReporterProvider reporter={{ reportError: vi.fn(), publish: vi.fn() }}>
      <CheckpointCards appStore={appStore} client={client} sessionId="session-1" projectDir="/fixture" projects={projects} />
    </NoticeReporterProvider>
  ));
}

it("submits an applied file change as that checkpoint's decision", async () => {
  const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
  mountCards([contentCheckpoint()], stubClient({ resolveCheckpoint }));
  fireEvent.click(screen.getByTestId("content-apply-approve"));
  await waitFor(() => expect(resolveCheckpoint).toHaveBeenCalledOnce());
  expect(resolveCheckpoint.mock.calls[0]?.[1]).toBe("content-checkpoint-1");
  expect(resolveCheckpoint.mock.calls[0]?.[2]).toMatchObject({ kind: "content_apply", decision: "approve" });
});

it("removes the path's review rule before applying when review is skipped for good", async () => {
  const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
  const updateReviewSettings = vi.fn().mockResolvedValue({});
  const getReviewSettings = vi.fn().mockResolvedValue({ review_paths: [{ path: "notes.txt" }, { path: "other.txt" }] });
  mountCards([contentCheckpoint()], stubClient({ resolveCheckpoint, updateReviewSettings, getReviewSettings }));
  fireEvent.click(screen.getByTestId("content-apply-skip-face"));
  flush();
  fireEvent.click(screen.getByTestId("approval-grant-menu").querySelector('[data-offer-id="always"]')!);
  flush();
  await waitFor(() => expect(resolveCheckpoint).toHaveBeenCalledOnce());
  expect(updateReviewSettings).toHaveBeenCalledWith({ review_paths: [{ path: "other.txt" }] }, "project");
  expect(resolveCheckpoint.mock.calls[0]?.[2]).toMatchObject({ kind: "content_apply", decision: "approve" });
});

it("keeps a failed decision's notice on its queue row after another card takes over", async () => {
  const failure = new LycaonApiError("Fixture message", 422, "approval_capacity_exceeded", {
    title: "Fixture failure title",
    retryable: false,
    scope: "session",
  });
  const resolveCheckpoint = vi.fn().mockRejectedValue(failure);
  mountCards([checkpoint(), { ...checkpoint(), checkpointId: "checkpoint-2" }], stubClient({ resolveCheckpoint }));
  fireEvent.click(screen.getByTestId("approval-approve-primary"));
  await screen.findByTestId("approval-decision-error");
  expect(screen.queryByTestId("checkpoint-queue-error")).toBeNull();
  fireEvent.click(screen.getByTestId("checkpoint-queue-row"));
  const row = await waitFor(() => {
    const failed = screen.getByTestId("checkpoint-queue-row");
    expect(failed.getAttribute("data-checkpoint-id")).toBe("checkpoint-1");
    return failed;
  });
  expect(row.querySelector('[data-testid="checkpoint-queue-error"]')?.textContent).toContain("Fixture failure title");
});

it("keeps a failed approval pending, shows its recovery on the card, and permits rejection", async () => {
  const appStore = createAppStore();
  const card = checkpoint();
  appStore.actions.setCurrentSession({
    mode: "agent" as const,
    started: true,
    root_session_id: "session-1",
    id: "session-1", project_id: "project", owner_person_id: "person",
    workspace_path: "/fixture", posture: "build", status: "busy",
    created_at: "t", activity_at: "t", updated_at: "t",
  });
  appStore.actions.setPendingCheckpoints("session-1", appStore.state.sessionViewEpoch, appStore.state.checkpointEventEpoch, [card]);
  const failure = new LycaonApiError("This approval exceeds the app’s decision capacity. The action is still waiting for your decision.", 422, "approval_capacity_exceeded", {
    title: "Approval could not be applied",
    suggestedAction: "Reject the action or stop the session.",
    retryable: false,
    scope: "session",
  });
  const resolveCheckpoint = vi.fn().mockRejectedValueOnce(failure).mockResolvedValue(undefined);
  const reportError = vi.fn();
  render(() => (
    <NoticeReporterProvider reporter={{ reportError, publish: vi.fn() }}>
      <CheckpointCards appStore={appStore} client={stubClient({ resolveCheckpoint })}
        sessionId="session-1" projectDir="/fixture" projects={mockProjectsStore()} />
    </NoticeReporterProvider>
  ));
  const approve = screen.getByTestId("approval-approve-primary");
  const originalChoice = approve.textContent;
  fireEvent.click(approve);
  const notice = await screen.findByTestId("approval-decision-error");
  expect(notice.getAttribute("data-code")).toBe("approval_capacity_exceeded");
  expect(notice.textContent).toContain("still waiting for your decision");
  expect(notice.textContent).toContain("Reject the action or stop the session");
  expect(screen.getByTestId("tool-approval-card").contains(notice)).toBe(true);
  expect((approve as HTMLButtonElement).disabled).toBe(false);
  expect(approve.textContent).toBe(originalChoice);
  expect(reportError).not.toHaveBeenCalled();
  fireEvent.click(screen.getByTestId("approval-no"));
  await waitFor(() => expect(resolveCheckpoint).toHaveBeenCalledTimes(2));
  expect(resolveCheckpoint.mock.calls[1]?.[2]).toMatchObject({ kind: "tool_approval", action: "reject" });
  await waitFor(() => expect(screen.queryByTestId("approval-decision-error")).toBeNull());
});

it("refuses vanished leaf and vanished parent on path_access card, then allows explicit valid ancestor", async () => {
  const pathCard: PendingCheckpoint = {
    ...checkpoint(),
    tool_approval: {
      ...checkpoint().tool_approval!,
      plan: {
        ...checkpoint().tool_approval!.plan!,
        subject: { kind: "path_access", title: "Write outside the project", targets: [] },
        path_subjects: [
          {
            path: "/private/var/folders/k6/T/TemporaryItems/xcode-leaf",
            access: "write",
            folder: true,
            exact: false,
            create: ["/private/var/folders/k6/T/TemporaryItems/xcode-leaf"],
          },
        ],
        recommended_option_id: "path_access_chat",
        options: [
          {
            id: "path_access_once",
            kind: "current_action",
            rung: "once",
            title: "Allow once",
            coverage: "this command only",
            expires_when: "after this action",
            reask_when: "the action runs again",
            decision_action: "approve",
            disabled: true,
            note: "This command has already finished; choose a duration for future commands.",
          },
          {
            id: "path_access_chat",
            kind: "lease",
            rung: "chat",
            scope: "chat",
            title: "Allow for this chat",
            coverage: "writes anything in `/private/var/folders/k6/T/TemporaryItems/xcode-leaf`",
            expires_when: "when this chat is deleted",
            reask_when: "a different path is accessed",
            decision_action: "approve",
          },
        ],
      },
    },
  };

  const parentMissing = new LycaonApiError(
    "The parent folder disappeared before this approval was applied.",
    409,
    "approval_path_unavailable",
    {
      title: "Path approval could not be applied",
      suggestedAction: "Dismiss this request or choose an existing accessible folder.",
      retryable: false,
      scope: "session",
    },
  );
  const vanishedParent = new LycaonApiError(
    "This path disappeared before the approval was applied.",
    409,
    "approval_path_unavailable",
    {
      title: "Path approval could not be applied",
      suggestedAction: "Dismiss this request or choose an existing accessible folder.",
      retryable: false,
      scope: "session",
    },
  );
  const resolveCheckpoint = vi
    .fn()
    .mockRejectedValueOnce(parentMissing)
    .mockRejectedValueOnce(vanishedParent)
    .mockResolvedValueOnce(undefined);
  mountCards([pathCard], stubClient({ resolveCheckpoint }));

  // Rung 0 (leaf under vanished parent) -> refused with approval_path_unavailable.
  fireEvent.click(screen.getByTestId("approval-approve-primary"));
  const notice0 = await screen.findByTestId("approval-decision-error");
  expect(notice0.getAttribute("data-code")).toBe("approval_path_unavailable");
  expect(resolveCheckpoint.mock.calls[0]?.[2]).toMatchObject({
    kind: "tool_approval",
    action: "approve",
    option_id: "path_access_chat",
    path_rungs: [0],
  });

  // Rung 1 (the vanished immediate parent TemporaryItems) -> also refused.
  fireEvent.click(screen.getByTestId("approval-path-wider-0"));
  flush();
  fireEvent.click(screen.getByTestId("approval-approve-primary"));
  await waitFor(() => expect(resolveCheckpoint).toHaveBeenCalledTimes(2));
  expect(resolveCheckpoint.mock.calls[1]?.[2]).toMatchObject({
    kind: "tool_approval",
    action: "approve",
    option_id: "path_access_chat",
    path_rungs: [1],
  });
  const notice1 = await screen.findByTestId("approval-decision-error");
  expect(notice1.getAttribute("data-code")).toBe("approval_path_unavailable");

  // Rung 2 (the known valid existing ancestor /private/var/folders/k6/T) -> accepted with explicit consent.
  fireEvent.click(screen.getByTestId("approval-path-wider-0"));
  flush();
  fireEvent.click(screen.getByTestId("approval-approve-primary"));
  await waitFor(() => expect(resolveCheckpoint).toHaveBeenCalledTimes(3));
  expect(resolveCheckpoint.mock.calls[2]?.[2]).toMatchObject({
    kind: "tool_approval",
    action: "approve",
    option_id: "path_access_chat",
    path_rungs: [2],
  });
  await waitFor(() => expect(screen.queryByTestId("approval-decision-error")).toBeNull());
});

it("permits dismissing a path_access card after approval_path_unavailable with no fallback grant", async () => {
  const pathCard: PendingCheckpoint = {
    ...checkpoint(),
    tool_approval: {
      ...checkpoint().tool_approval!,
      plan: {
        ...checkpoint().tool_approval!.plan!,
        subject: { kind: "path_access", title: "Write outside the project", targets: [] },
        path_subjects: [
          {
            path: "/private/var/folders/k6/T/TemporaryItems/xcode-leaf",
            access: "write",
            folder: true,
            exact: false,
            create: ["/private/var/folders/k6/T/TemporaryItems/xcode-leaf"],
          },
        ],
        recommended_option_id: "path_access_chat",
        options: [
          {
            id: "path_access_chat",
            kind: "lease",
            rung: "chat",
            scope: "chat",
            title: "Allow for this chat",
            coverage: "writes anything in `/private/var/folders/k6/T/TemporaryItems/xcode-leaf`",
            expires_when: "when this chat is deleted",
            reask_when: "a different path is accessed",
            decision_action: "approve",
          },
        ],
      },
    },
  };

  const failure = new LycaonApiError(
    "The parent folder disappeared before this approval was applied.",
    409,
    "approval_path_unavailable",
    {
      title: "Path approval could not be applied",
      suggestedAction: "Dismiss this request or choose an existing accessible folder.",
      retryable: false,
      scope: "session",
    },
  );
  const resolveCheckpoint = vi.fn().mockRejectedValueOnce(failure).mockResolvedValueOnce(undefined);
  mountCards([pathCard], stubClient({ resolveCheckpoint }));

  fireEvent.click(screen.getByTestId("approval-approve-primary"));
  const notice = await screen.findByTestId("approval-decision-error");
  expect(notice.getAttribute("data-code")).toBe("approval_path_unavailable");

  // Dismiss via Reject ("No") -> sends reject with no option_id or path_rungs (no fallback grant).
  fireEvent.click(screen.getByTestId("approval-no"));
  await waitFor(() => expect(resolveCheckpoint).toHaveBeenCalledTimes(2));
  const rejectBody = resolveCheckpoint.mock.calls[1]?.[2];
  expect(rejectBody).toMatchObject({ kind: "tool_approval", action: "reject" });
  expect(rejectBody).not.toHaveProperty("option_id");
  expect(rejectBody).not.toHaveProperty("path_rungs");
  await waitFor(() => expect(screen.queryByTestId("approval-decision-error")).toBeNull());
});
