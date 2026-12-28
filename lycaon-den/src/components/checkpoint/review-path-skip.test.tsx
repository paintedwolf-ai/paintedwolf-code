import { createRoot, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { LycaonApiError } from "../../api/http.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { ContentReviewRule } from "../../api/types.ts";
import type { PendingCheckpoint } from "../../chat/checkpoint/checkpoint-model.ts";
import { NoticeReporterProvider } from "../../notices/notice-reporter.tsx";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { contentCheckpoint } from "./approval-card-test-fixtures.ts";
import { CheckpointCards } from "./CheckpointCards.tsx";
import { createCheckpointDecisions } from "./checkpoint-decisions.ts";
import { canSafelySkipReviewPath, planReviewPathSkip } from "./review-path-skip.ts";

beforeEach(() => {
  vi.clearAllMocks();
});

afterEach(() => {
  cleanup();
});

function mountCards(cards: PendingCheckpoint[], client: LycaonClient, reportError = vi.fn()) {
  const appStore = createAppStore();
  appStore.actions.setCurrentSession({
    mode: "agent" as const,
    started: true,
    root_session_id: "session-1",
    id: "session-1",
    project_id: "project",
    owner_person_id: "person",
    workspace_path: "/fixture",
    posture: "build",
    status: "busy",
    created_at: "t",
    activity_at: "t",
    updated_at: "t",
  });
  appStore.actions.setPendingCheckpoints(
    "session-1",
    appStore.state.sessionViewEpoch,
    appStore.state.checkpointEventEpoch,
    cards,
  );
  const projects = mockProjectsStore([
    { id: "project", roots: [{ id: "root", path: "/fixture", is_primary: true }] },
  ] as never);
  return render(() => (
    <NoticeReporterProvider reporter={{ reportError, publish: vi.fn() }}>
      <CheckpointCards
        appStore={appStore}
        client={client}
        sessionId="session-1"
        projectDir="/fixture"
        projects={projects}
      />
    </NoticeReporterProvider>
  ));
}

function makeDecisions(client: LycaonClient) {
  return createRoot((dispose) => {
    const reportError = vi.fn();
    const owner = createCheckpointDecisions({
      client,
      projectId: () => "project",
      sessionId: () => "session-1",
      onStart: vi.fn(),
      reportError,
    });
    return { owner, reportError, dispose };
  });
}

describe("planReviewPathSkip", () => {
  const fixedNow = Date.parse("2026-12-28T12:00:00.000Z");

  it.each(["day", "always"] as const)("rejects broad wildcard, glob, parent directory, and overlapping exact+broad rules (%s)", (mode) => {
    const cases: Array<{ path: string; rules: ContentReviewRule[] }> = [
      { path: "notes.txt", rules: [{ path: "**" }] },
      { path: "notes.txt", rules: [{ path: "*" }] },
      { path: "notes.txt", rules: [{ path: "*.txt" }] },
      { path: "docs/notes.txt", rules: [{ path: "docs" }] },
      { path: "docs/notes.txt", rules: [{ path: "docs/**" }] },
      { path: "notes.txt", rules: [{ path: "notes.txt" }, { path: "**" }] },
      { path: "docs/notes.txt", rules: [{ path: "docs/notes.txt" }, { path: "docs" }] },
    ];
    for (const tc of cases) {
      expect(planReviewPathSkip(tc.rules, "write", tc.path, mode, fixedNow).safe).toBe(false);
    }
  });

  it.each(["day", "always"] as const)("rejects paths containing literal glob metacharacters (%s)", (mode) => {
    for (const tricky of ["routes/[id].tsx", "notes*.txt", "file?.txt"]) {
      const rules: ContentReviewRule[] = [{ path: tricky }];
      expect(planReviewPathSkip(rules, "write", tricky, mode, fixedNow).safe).toBe(false);
    }
  });

  it("preserves sibling exact rules, unrelated-tool broad rules, and non-covering broad rules", () => {
    const rules: ContentReviewRule[] = [
      { path: "notes.txt" },
      { path: "other.txt" },
      { tool: "edit", path: "**" },
      { tool: "edit", path: "notes.txt" },
      { path: "docs/**" },
    ];

    const temp = planReviewPathSkip(rules, "write", "notes.txt", "day", fixedNow);
    expect(temp.safe).toBe(true);
    if (temp.safe) {
      expect(temp.reviewPaths).toEqual([
        { path: "notes.txt", disabled_until_at: "2026-12-29T12:00:00.000Z" },
        { path: "other.txt" },
        { tool: "edit", path: "**" },
        { tool: "edit", path: "notes.txt" },
        { path: "docs/**" },
      ]);
    }

    const perm = planReviewPathSkip(rules, "write", "notes.txt", "always", fixedNow);
    expect(perm.safe).toBe(true);
    if (perm.safe) {
      expect(perm.reviewPaths).toEqual([
        { path: "other.txt" },
        { tool: "edit", path: "**" },
        { tool: "edit", path: "notes.txt" },
        { path: "docs/**" },
      ]);
    }
  });

  it("ignores already-paused broad rules when an exact rule exists", () => {
    const rules: ContentReviewRule[] = [
      { path: "notes.txt" },
      { path: "**", disabled_until_at: "2026-12-29T00:00:00.000Z" },
    ];
    expect(canSafelySkipReviewPath(rules, "write", "notes.txt", fixedNow)).toBe(true);
  });
});

describe("content apply skip UI and submission", () => {
  it("does not offer skip when only broad or overlapping rules exist, while keeping ordinary selective apply", async () => {
    const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
    const getReviewSettings = vi.fn().mockResolvedValue({
      review_paths: [{ path: "notes.txt" }, { path: "**" }],
    });
    mountCards([contentCheckpoint()], stubClient({ resolveCheckpoint, getReviewSettings }));

    await waitFor(() => expect(getReviewSettings).toHaveBeenCalledWith("project"));
    flush();
    expect(screen.queryByTestId("content-apply-skip-face")).toBeNull();

    // Ordinary selective apply remains functional.
    const boxes = screen.getByTestId("content-apply-hunks").querySelectorAll<HTMLInputElement>('input[type="checkbox"]');
    fireEvent.click(boxes[1]!);
    flush();
    fireEvent.click(screen.getByTestId("content-apply-approve"));
    await waitFor(() => expect(resolveCheckpoint).toHaveBeenCalledOnce());
    expect(resolveCheckpoint.mock.calls[0]?.[2]).toEqual({
      kind: "content_apply",
      decision: "approve_partial",
      approved_hunks: ["host-hunk-1"],
    });
  });

  it.each(["day", "always"] as const)("forwards exact selected hunk IDs on %s skip and disables both actions when zero hunks are selected", async (mode) => {
    const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
    const updateReviewSettings = vi.fn().mockResolvedValue({});
    const getReviewSettings = vi.fn().mockResolvedValue({
      review_paths: [{ path: "notes.txt" }, { path: "other.txt" }],
    });
    mountCards([contentCheckpoint()], stubClient({ resolveCheckpoint, updateReviewSettings, getReviewSettings }));

    const skipFace = (await screen.findByTestId("content-apply-skip-face")) as HTMLButtonElement;
    const approveBtn = screen.getByTestId("content-apply-approve") as HTMLButtonElement;
    const boxes = screen.getByTestId("content-apply-hunks").querySelectorAll<HTMLInputElement>('input[type="checkbox"]');

    // Uncheck both hunks -> both primary apply and skip menu must be disabled.
    fireEvent.click(boxes[0]!);
    fireEvent.click(boxes[1]!);
    flush();
    expect(approveBtn.disabled).toBe(true);
    expect(skipFace.disabled).toBe(true);

    // Re-check only host-hunk-1 -> skip sends approve_partial with exact selected ID.
    fireEvent.click(boxes[0]!);
    flush();
    expect(approveBtn.disabled).toBe(false);
    expect(skipFace.disabled).toBe(false);

    fireEvent.click(skipFace);
    flush();
    fireEvent.click(screen.getByTestId("approval-grant-menu").querySelector(`[data-offer-id="${mode}"]`)!);
    flush();

    await waitFor(() => expect(updateReviewSettings).toHaveBeenCalledOnce());
    expect(resolveCheckpoint).toHaveBeenCalledExactlyOnceWith("session-1", "content-checkpoint-1", {
      kind: "content_apply",
      decision: "approve_partial",
      approved_hunks: ["host-hunk-1"],
    });
  });

  it("preserves legitimate no-hunks flow for both apply and skip", async () => {
    const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
    const updateReviewSettings = vi.fn().mockResolvedValue({});
    const getReviewSettings = vi.fn().mockResolvedValue({
      review_paths: [{ path: "notes.txt" }, { path: "other.txt" }],
    });
    const base = contentCheckpoint();
    const noHunks: PendingCheckpoint = {
      ...base,
      content_apply: { ...base.content_apply!, hunks: [] },
    };
    mountCards([noHunks], stubClient({ resolveCheckpoint, updateReviewSettings, getReviewSettings }));

    const skipFace = (await screen.findByTestId("content-apply-skip-face")) as HTMLButtonElement;
    const approveBtn = screen.getByTestId("content-apply-approve") as HTMLButtonElement;
    expect(approveBtn.disabled).toBe(false);
    expect(skipFace.disabled).toBe(false);

    fireEvent.click(skipFace);
    flush();
    fireEvent.click(screen.getByTestId("approval-grant-menu").querySelector('[data-offer-id="always"]')!);
    flush();

    await waitFor(() => expect(updateReviewSettings).toHaveBeenCalledOnce());
    expect(resolveCheckpoint).toHaveBeenCalledExactlyOnceWith("session-1", "content-checkpoint-1", {
      kind: "content_apply",
      decision: "approve",
    });
  });

  it("rejects zero selected hunks at submission before any settings read or write", async () => {
    const getReviewSettings = vi.fn().mockResolvedValue({ review_paths: [{ path: "notes.txt" }] });
    const updateReviewSettings = vi.fn().mockResolvedValue({});
    const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
    const { owner, dispose } = makeDecisions(stubClient({ getReviewSettings, updateReviewSettings, resolveCheckpoint }));

    await owner.onContentApply(contentCheckpoint(), { decision: "approve_partial", approvedHunks: [] });
    await owner.skipReviewPath(contentCheckpoint(), "day", { decision: "approve_partial", approvedHunks: [] });
    await owner.skipReviewPath(contentCheckpoint(), "always", { decision: "approve", approvedHunks: [] });

    expect(getReviewSettings).not.toHaveBeenCalled();
    expect(updateReviewSettings).not.toHaveBeenCalled();
    expect(resolveCheckpoint).not.toHaveBeenCalled();
    dispose();
  });

  it("rechecks authoritative settings before commit and aborts if a broad rule appeared after render", async () => {
    const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
    const updateReviewSettings = vi.fn().mockResolvedValue({});
    const getReviewSettings = vi
      .fn()
      .mockResolvedValueOnce({ review_paths: [{ path: "notes.txt" }, { path: "other.txt" }] })
      .mockResolvedValueOnce({ review_paths: [{ path: "notes.txt" }, { path: "**" }] });

    mountCards([contentCheckpoint()], stubClient({ resolveCheckpoint, updateReviewSettings, getReviewSettings }));
    const skipFace = await screen.findByTestId("content-apply-skip-face");
    fireEvent.click(skipFace);
    flush();
    fireEvent.click(screen.getByTestId("approval-grant-menu").querySelector('[data-offer-id="always"]')!);
    flush();

    await screen.findByTestId("approval-decision-error");
    expect(getReviewSettings).toHaveBeenCalledTimes(2);
    expect(updateReviewSettings).not.toHaveBeenCalled();
    expect(resolveCheckpoint).not.toHaveBeenCalled();
  });

  it("does not write review settings when checkpoint resolution fails, allowing clean retry", async () => {
    const events: string[] = [];
    const getReviewSettings = vi.fn(async () => {
      events.push("get");
      return { review_paths: [{ path: "notes.txt" }, { path: "other.txt" }] };
    });
    const resolveCheckpoint = vi
      .fn()
      .mockImplementationOnce(async () => {
        events.push("resolve:fail");
        throw new LycaonApiError("Still pending", 422, "approval_capacity_exceeded");
      })
      .mockImplementationOnce(async () => {
        events.push("resolve:ok");
      });
    const updateReviewSettings = vi.fn(async () => {
      events.push("update");
      return {};
    });

    const { owner, dispose } = makeDecisions(stubClient({ getReviewSettings, updateReviewSettings, resolveCheckpoint }));

    await owner.skipReviewPath(contentCheckpoint(), "always", {
      decision: "approve_partial",
      approvedHunks: ["host-hunk-1"],
    });
    expect(updateReviewSettings).not.toHaveBeenCalled();
    expect(owner.notice("content-checkpoint-1")?.code).toBe("approval_capacity_exceeded");

    // Retrying succeeds cleanly because settings were never mutated on the failed attempt.
    await owner.skipReviewPath(contentCheckpoint(), "always", {
      decision: "approve_partial",
      approvedHunks: ["host-hunk-1"],
    });
    expect(events).toEqual(["get", "resolve:fail", "get", "resolve:ok", "update"]);
    expect(updateReviewSettings).toHaveBeenCalledExactlyOnceWith({ review_paths: [{ path: "other.txt" }] }, "project");
    dispose();
  });

  it("keeps checkpoint committed and reports error if settings persistence fails after resolution", async () => {
    const settingsErr = new Error("settings store unavailable");
    const getReviewSettings = vi.fn().mockResolvedValue({
      review_paths: [{ path: "notes.txt" }, { path: "other.txt" }],
    });
    const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
    const updateReviewSettings = vi.fn().mockRejectedValueOnce(settingsErr);

    const { owner, reportError, dispose } = makeDecisions(
      stubClient({ getReviewSettings, updateReviewSettings, resolveCheckpoint }),
    );

    await owner.skipReviewPath(contentCheckpoint(), "day", { decision: "approve" });
    expect(resolveCheckpoint).toHaveBeenCalledOnce();
    expect(updateReviewSettings).toHaveBeenCalledOnce();
    expect(reportError).toHaveBeenCalledWith(settingsErr);
    expect(owner.notice("content-checkpoint-1")).toBeUndefined();
    expect(owner.pending("content-checkpoint-1")).toBe(true);
    dispose();
  });
});
