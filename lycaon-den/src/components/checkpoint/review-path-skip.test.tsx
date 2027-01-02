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
import { canSafelySkipReviewPath } from "./review-path-skip.ts";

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

describe("canSafelySkipReviewPath", () => {
  const fixedNow = Date.parse("2026-12-28T12:00:00.000Z");

  it("declines broad wildcards, globs, parent directories, cross-tool rules, and metacharacters conservatively", () => {
    const unsafeCases: Array<{ path: string; rules: ContentReviewRule[] }> = [
      { path: "notes.txt", rules: [{ tool: "write", path: "**" }] },
      { path: "notes.txt", rules: [{ tool: "write", path: "*" }] },
      { path: "notes.txt", rules: [{ tool: "write", path: "*.txt" }] },
      { path: "docs/notes.txt", rules: [{ tool: "write", path: "docs" }] },
      { path: "docs/notes.txt", rules: [{ tool: "write", path: "docs/**" }] },
      { path: "notes.txt", rules: [{ tool: "write", path: "notes.txt" }, { tool: "write", path: "**" }] },
      { path: "docs/notes.txt", rules: [{ tool: "write", path: "docs/notes.txt" }, { tool: "write", path: "docs" }] },
      { path: "notes.txt", rules: [{ path: "notes.txt" }] },
      { path: "routes/[id].tsx", rules: [{ tool: "write", path: "routes/[id].tsx" }] },
      { path: "notes*.txt", rules: [{ tool: "write", path: "notes*.txt" }] },
      { path: "src\\notes.txt", rules: [{ tool: "write", path: "src\\notes.txt" }] },
    ];
    for (const tc of unsafeCases) {
      expect(canSafelySkipReviewPath(tc.rules, "write", tc.path, fixedNow)).toBe(false);
    }
  });

  it("allows exact-path exact-tool rules alongside unrelated-tool or paused broad rules", () => {
    const rules: ContentReviewRule[] = [
      { tool: "write", path: "notes.txt" },
      { tool: "write", path: "other.txt" },
      { tool: "edit", path: "**" },
      { tool: "write", path: "**", disabled_until_at: "2026-12-29T00:00:00.000Z" },
    ];
    expect(canSafelySkipReviewPath(rules, "write", "notes.txt", fixedNow)).toBe(true);
    expect(
      canSafelySkipReviewPath(rules, "write", "notes.txt", fixedNow, [
        { tool: "write", path: "notes.txt" },
      ]),
    ).toBe(false);
    expect(
      canSafelySkipReviewPath(rules, "write", "notes.txt", fixedNow, [
        { tool: "edit", path: "**" },
        { tool: "write", path: "notes.txt", disabled_until_at: "2026-12-29T00:00:00.000Z" },
      ]),
    ).toBe(true);
  });
});

describe("content apply skip UI and submission", () => {
  it("does not offer skip when broad or cross-tool rules exist, while keeping ordinary selective apply", async () => {
    const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
    const getReviewSettings = vi.fn().mockResolvedValue({
      review_paths: [{ tool: "edit", path: "notes.txt" }, { tool: "edit", path: "**" }],
      owned_review_paths: [{ tool: "edit", path: "notes.txt" }, { tool: "edit", path: "**" }],
      inherited_review_paths: [],
    });
    mountCards([contentCheckpoint()], stubClient({ resolveCheckpoint, getReviewSettings }));

    await waitFor(() => expect(getReviewSettings).toHaveBeenCalledWith("project"));
    flush();
    expect(screen.queryByTestId("content-apply-skip-face")).toBeNull();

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

  it("does not offer skip for an inherited rule or an owned rule covered by an active inherited rule", async () => {
    const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
    const getReviewSettings = vi.fn().mockResolvedValue({
      review_paths: [{ tool: "edit", path: "notes.txt" }],
      owned_review_paths: [],
      inherited_review_paths: [{ tool: "edit", path: "notes.txt" }],
    });
    const first = mountCards([contentCheckpoint()], stubClient({ resolveCheckpoint, getReviewSettings }));
    await waitFor(() => expect(getReviewSettings).toHaveBeenCalledWith("project"));
    flush();
    expect(screen.queryByTestId("content-apply-skip-face")).toBeNull();
    first.unmount();

    const getCoveredSettings = vi.fn().mockResolvedValue({
      review_paths: [{ tool: "edit", path: "notes.txt" }, { tool: "edit", path: "**" }],
      owned_review_paths: [{ tool: "edit", path: "notes.txt" }],
      inherited_review_paths: [{ tool: "edit", path: "**" }],
    });
    mountCards([contentCheckpoint()], stubClient({ resolveCheckpoint, getReviewSettings: getCoveredSettings }));
    await waitFor(() => expect(getCoveredSettings).toHaveBeenCalledWith("project"));
    flush();
    expect(screen.queryByTestId("content-apply-skip-face")).toBeNull();
  });

  it.each(["day", "always"] as const)("forwards exact selected hunk IDs and calls narrow skipReviewPath on %s", async (mode) => {
    const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
    const skipReviewPath = vi.fn().mockResolvedValue({});
    const getReviewSettings = vi.fn().mockResolvedValue({
      review_paths: [{ tool: "edit", path: "notes.txt" }, { tool: "edit", path: "other.txt" }],
      owned_review_paths: [{ tool: "edit", path: "notes.txt" }, { tool: "edit", path: "other.txt" }],
      inherited_review_paths: [],
    });
    mountCards([contentCheckpoint()], stubClient({ resolveCheckpoint, skipReviewPath, getReviewSettings }));

    const skipFace = (await screen.findByTestId("content-apply-skip-face")) as HTMLButtonElement;
    const approveBtn = screen.getByTestId("content-apply-approve") as HTMLButtonElement;
    const boxes = screen.getByTestId("content-apply-hunks").querySelectorAll<HTMLInputElement>('input[type="checkbox"]');

    fireEvent.click(boxes[0]!);
    fireEvent.click(boxes[1]!);
    flush();
    expect(approveBtn.disabled).toBe(true);
    expect(skipFace.disabled).toBe(true);

    fireEvent.click(boxes[0]!);
    flush();
    expect(approveBtn.disabled).toBe(false);
    expect(skipFace.disabled).toBe(false);

    fireEvent.click(skipFace);
    flush();
    fireEvent.click(screen.getByTestId("approval-grant-menu").querySelector(`[data-offer-id="${mode}"]`)!);
    flush();

    await waitFor(() => expect(skipReviewPath).toHaveBeenCalledOnce());
    expect(resolveCheckpoint).toHaveBeenCalledExactlyOnceWith("session-1", "content-checkpoint-1", {
      kind: "content_apply",
      decision: "approve_partial",
      approved_hunks: ["host-hunk-1"],
    });
    expect(skipReviewPath).toHaveBeenCalledExactlyOnceWith(
      { path: "notes.txt", tool: "edit", mode },
      "project",
    );
  });

  it("preserves legitimate no-hunks flow for both apply and skip", async () => {
    const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
    const skipReviewPath = vi.fn().mockResolvedValue({});
    const getReviewSettings = vi.fn().mockResolvedValue({
      review_paths: [{ tool: "edit", path: "notes.txt" }, { tool: "edit", path: "other.txt" }],
      owned_review_paths: [{ tool: "edit", path: "notes.txt" }, { tool: "edit", path: "other.txt" }],
      inherited_review_paths: [],
    });
    const base = contentCheckpoint();
    const noHunks: PendingCheckpoint = {
      ...base,
      content_apply: { ...base.content_apply!, hunks: [] },
    };
    mountCards([noHunks], stubClient({ resolveCheckpoint, skipReviewPath, getReviewSettings }));

    const skipFace = (await screen.findByTestId("content-apply-skip-face")) as HTMLButtonElement;
    const approveBtn = screen.getByTestId("content-apply-approve") as HTMLButtonElement;
    expect(approveBtn.disabled).toBe(false);
    expect(skipFace.disabled).toBe(false);

    fireEvent.click(skipFace);
    flush();
    fireEvent.click(screen.getByTestId("approval-grant-menu").querySelector('[data-offer-id="always"]')!);
    flush();

    await waitFor(() => expect(skipReviewPath).toHaveBeenCalledOnce());
    expect(resolveCheckpoint).toHaveBeenCalledExactlyOnceWith("session-1", "content-checkpoint-1", {
      kind: "content_apply",
      decision: "approve",
    });
    expect(skipReviewPath).toHaveBeenCalledExactlyOnceWith(
      { path: "notes.txt", tool: "edit", mode: "always" },
      "project",
    );
  });

  it("rejects zero selected hunks at submission before any resolution or skip call", async () => {
    const skipReviewPath = vi.fn().mockResolvedValue({});
    const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
    const { owner, dispose } = makeDecisions(stubClient({ skipReviewPath, resolveCheckpoint }));

    await owner.onContentApply(contentCheckpoint(), { decision: "approve_partial", approvedHunks: [] });
    await owner.skipReviewPath(contentCheckpoint(), "day", { decision: "approve_partial", approvedHunks: [] });
    await owner.skipReviewPath(contentCheckpoint(), "always", { decision: "approve", approvedHunks: [] });

    expect(skipReviewPath).not.toHaveBeenCalled();
    expect(resolveCheckpoint).not.toHaveBeenCalled();
    dispose();
  });

  it("does not call skipReviewPath when checkpoint resolution fails, allowing clean retry", async () => {
    const events: string[] = [];
    const resolveCheckpoint = vi
      .fn()
      .mockImplementationOnce(async () => {
        events.push("resolve:fail");
        throw new LycaonApiError("Still pending", 422, "approval_capacity_exceeded");
      })
      .mockImplementationOnce(async () => {
        events.push("resolve:ok");
      });
    const skipReviewPath = vi.fn(async () => {
      events.push("skip");
      return {};
    });

    const { owner, dispose } = makeDecisions(stubClient({ skipReviewPath, resolveCheckpoint }));

    await owner.skipReviewPath(contentCheckpoint(), "always", {
      decision: "approve_partial",
      approvedHunks: ["host-hunk-1"],
    });
    expect(skipReviewPath).not.toHaveBeenCalled();
    expect(owner.notice("content-checkpoint-1")?.code).toBe("approval_capacity_exceeded");

    await owner.skipReviewPath(contentCheckpoint(), "always", {
      decision: "approve_partial",
      approvedHunks: ["host-hunk-1"],
    });
    expect(events).toEqual(["resolve:fail", "resolve:ok", "skip"]);
    expect(skipReviewPath).toHaveBeenCalledExactlyOnceWith(
      { path: "notes.txt", tool: "edit", mode: "always" },
      "project",
    );
    dispose();
  });

  it("preserves completed resolution and never re-approves if host skipReviewPath rejects", async () => {
    const skipErr = new LycaonApiError("Broad rule added concurrently", 400, "invalid_request");
    const resolveCheckpoint = vi.fn().mockResolvedValue(undefined);
    const skipReviewPath = vi.fn().mockRejectedValueOnce(skipErr);

    const { owner, reportError, dispose } = makeDecisions(
      stubClient({ skipReviewPath, resolveCheckpoint }),
    );

    await owner.skipReviewPath(contentCheckpoint(), "day", { decision: "approve" });
    expect(resolveCheckpoint).toHaveBeenCalledOnce();
    expect(skipReviewPath).toHaveBeenCalledOnce();
    expect(reportError).toHaveBeenCalledWith(skipErr);
    expect(owner.notice("content-checkpoint-1")).toBeUndefined();
    expect(owner.pending("content-checkpoint-1")).toBe(true);

    // Calling skipReviewPath again for the already-committed checkpoint must never re-approve.
    await owner.skipReviewPath(contentCheckpoint(), "day", { decision: "approve" });
    expect(resolveCheckpoint).toHaveBeenCalledOnce();
    dispose();
  });
});
