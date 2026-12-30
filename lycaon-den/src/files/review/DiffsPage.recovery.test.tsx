import { cleanup, fireEvent, render, screen, waitFor, within } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, onTestFinished, vi } from "vitest";
import type { SourceWalkResponse } from "../../api/types.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import { selectProjectNoticeGroups } from "../../notices/notice-select.ts";
import { mockReaderViewport } from "../../test/reader-viewport-mock.ts";
import { stubFilesClient, type ComparisonLoader } from "../../test/source-client-fixture.ts";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import { walkEffectFixture } from "../walk/walk-fixtures.ts";
import { resetScopeResolutionForTests } from "../tree/scope-resolution.ts";
import { DiffsPage } from "./DiffsPage.tsx";
import type { DiffsAddress } from "./diffs-address.ts";
import { resetGitDiffsForTests } from "./git-diffs.ts";
import { resetFilesStagePaneForTests } from "./review-pane.ts";
import { invalidateTurnDiffs, resetTurnDiffsForTests } from "./turn-diffs.ts";

const TURN: DiffsAddress = { kind: "turn", sessionId: "s1", turn: 4, messageId: "s1-user-4" };

function walkFile(path: string, ordinal = 1): SourceWalkResponse["files"][number] {
  return {
    file_id: `file-${path}`,
    root_id: "r1",
    path,
    changed_since_presented: false,
    unpresented_agent_effects: 0,
    tip: { state: "content", sha256: `tip-${path}-${ordinal}` },
    head_match: "unknown",
    effects: [{ ...walkEffectFixture(`${path}-${ordinal}`, 4, ordinal), file_id: `file-${path}`, path }],
  };
}

afterEach(() => {
  cleanup();
  registerNoticePublisher(null);
  resetTurnDiffsForTests();
  resetGitDiffsForTests();
  resetScopeResolutionForTests();
  resetFilesStagePaneForTests();
});

describe("diffs page recovery, availability, and live turn updates", () => {
  it("retries failed file sections on Collapse all followed by Expand all", async () => {
    onTestFinished(mockReaderViewport());
    const store = createNoticeStore();
    registerNoticePublisher(store);
    let failA = true;
    const readComparison: ComparisonLoader = async (_projectId, target) => {
      const isFileA = "fileId" in target && target.fileId === "file-a.go";
      if (isFileA && failA) {
        throw new Error("transient read failure for a.go");
      }
      const text = isFileA ? "recovered-a\n" : "content-b\n";
      return {
        in_range: true,
        location_changed: false,
        before: { state: "content", size_bytes: 4, availability: "available", content: "old\n" },
        after: { state: "content", size_bytes: text.length, availability: "available", content: text },
      };
    };
    const client = stubFilesClient({
      listProjectSourceWalk: async () => ({
        baseline: "turn:s1,4",
        files: [walkFile("a.go"), walkFile("b.go")],
        turns: [],
        commands: [],
        git_changes: [],
        commit_available: true,
      }),
      digestSourceComparisons: async (_projectId: string, request: { sources: readonly unknown[] }) => ({
        digests: request.sources.map(() => ({
          in_range: true,
          changes_rows: 2,
          summary: {
            added: 1,
            removed: 1,
            rows: 2,
            before: { state: "content", size_bytes: 4, availability: "available" },
            after: { state: "content", size_bytes: 10, availability: "available" },
          },
        })),
      }),
      readComparison,
    });

    render(() => (
      <ResidentPresenceProvider presence="active">
        <DiffsPage projectId="p1" client={client} address={TURN} />
      </ResidentPresenceProvider>
    ));

    const fold = await screen.findByTestId("diffs-page-fold");
    await waitFor(() => {
      const text = screen.getByTestId("diffs-page").textContent ?? "";
      expect(text).toContain("content-b");
      const rows = selectProjectNoticeGroups(store.index()).find((group) => group.projectId === "p1")?.notices ?? [];
      expect(rows.length).toBeGreaterThan(0);
    });

    // Clear the transient fault, collapse all, then expand all: failed file a.go must reload.
    failA = false;
    fireEvent.click(fold);
    await waitFor(() => expect(fold.textContent).toBe("Expand all"));
    fireEvent.click(fold);
    await waitFor(() => expect(fold.textContent).toBe("Collapse all"));

    await waitFor(() => {
      const contents = screen.getByTestId("diffs-page").textContent ?? "";
      expect(contents).toContain("recovered-a");
      expect(contents).toContain("content-b");
    });
  });

  it("omits the 0 writes count when the comparison cannot be read", async () => {
    const client = stubFilesClient({
      listProjectSourceWalk: async () => {
        throw new Error("comparison store offline");
      },
    });

    render(() => (
      <ResidentPresenceProvider presence="active">
        <DiffsPage projectId="p1" client={client} address={TURN} />
      </ResidentPresenceProvider>
    ));

    const title = await screen.findByTestId("diffs-page-title");
    await waitFor(() => expect(title.textContent).toBe("Comparison unavailable"));
    expect(screen.getByTestId("diffs-page-stat").textContent?.trim()).toBe("");
  });

  it("does not re-publish a dismissed failure notice for file A when file B recovers", async () => {
    onTestFinished(mockReaderViewport());
    const store = createNoticeStore();
    registerNoticePublisher(store);

    let failB = true;
    const readComparison: ComparisonLoader = async (_projectId, target) => {
      if ("fileId" in target && target.fileId === "file-a.go") {
        throw new Error("failure for file A");
      }
      if ("fileId" in target && target.fileId === "file-b.go" && failB) {
        throw new Error("failure for file B");
      }
      return {
        in_range: true,
        location_changed: false,
        before: { state: "content", size_bytes: 4, availability: "available", content: "old\n" },
        after: { state: "content", size_bytes: 10, availability: "available", content: "fixed-b\n" },
      };
    };
    const client = stubFilesClient({
      listProjectSourceWalk: async () => ({
        baseline: "turn:s1,4",
        files: [walkFile("a.go"), walkFile("b.go")],
        turns: [],
        commands: [],
        git_changes: [],
        commit_available: true,
      }),
      digestSourceComparisons: async (_projectId: string, request: { sources: readonly unknown[] }) => ({
        digests: request.sources.map(() => ({
          in_range: true,
          changes_rows: 2,
          summary: {
            added: 1,
            removed: 1,
            rows: 2,
            before: { state: "content", size_bytes: 4, availability: "available" },
            after: { state: "content", size_bytes: 10, availability: "available" },
          },
        })),
      }),
      readComparison,
    });

    render(() => (
      <ResidentPresenceProvider presence="active">
        <DiffsPage projectId="p1" client={client} address={TURN} />
      </ResidentPresenceProvider>
    ));

    await waitFor(() => {
      const rows = selectProjectNoticeGroups(store.index()).find((group) => group.projectId === "p1")?.notices ?? [];
      expect(rows.length).toBeGreaterThan(0);
    });

    // Dismiss every active notice for p1.
    for (const row of selectProjectNoticeGroups(store.index()).find((group) => group.projectId === "p1")?.notices ?? []) {
      store.dismiss(row.id);
    }
    expect(selectProjectNoticeGroups(store.index()).find((group) => group.projectId === "p1")?.notices ?? []).toHaveLength(0);

    // Now file B recovers when toggled closed and reopened.
    failB = false;
    const headers = await screen.findAllByTestId("diffs-section-header");
    const toggleB = headers[1]!.querySelector(".den-diffs-section__band") as HTMLElement;
    fireEvent.click(toggleB);
    fireEvent.click(toggleB);

    await waitFor(() => {
      expect(screen.getByTestId("diffs-page").textContent).toContain("fixed-b");
    });
    expect(selectProjectNoticeGroups(store.index()).find((group) => group.projectId === "p1")?.notices ?? []).toHaveLength(0);
  });

  it("reloads an open turn page on invalidateTurnDiffs while leaving unaffected projects untouched", async () => {
    let p1Files = [walkFile("a.go", 1)];
    const listP1 = vi.fn(async () => ({
      baseline: "turn:s1,4",
      files: p1Files,
      turns: [],
      commands: [],
      git_changes: [],
      commit_available: true,
    }));
    const listP2 = vi.fn(async () => ({
      baseline: "turn:s2,4",
      files: [walkFile("other.go", 1)],
      turns: [],
      commands: [],
      git_changes: [],
      commit_available: true,
    }));
    const readComparison: ComparisonLoader = async () => ({
      in_range: true,
      location_changed: false,
      before: { state: "content", size_bytes: 4, availability: "available", content: "old\n" },
      after: { state: "content", size_bytes: 4, availability: "available", content: "new\n" },
    });
    const client1 = stubFilesClient({ listProjectSourceWalk: listP1, readComparison });
    const client2 = stubFilesClient({ listProjectSourceWalk: listP2, readComparison });

    render(() => (
      <ResidentPresenceProvider presence="active">
        <div data-testid="page-p1">
          <DiffsPage projectId="p1" client={client1} address={TURN} />
        </div>
        <div data-testid="page-p2">
          <DiffsPage projectId="p2" client={client2} address={{ ...TURN, sessionId: "s2" }} />
        </div>
      </ResidentPresenceProvider>
    ));

    await waitFor(() => expect(listP1).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(listP2).toHaveBeenCalledTimes(1));

    p1Files = [walkFile("a.go", 1), walkFile("b.go", 2)];
    invalidateTurnDiffs("p1");

    await waitFor(() => expect(listP1).toHaveBeenCalledTimes(2));
    await waitFor(() => {
      expect(within(screen.getByTestId("page-p1")).getByTestId("diffs-page").textContent).toContain("b.go");
    });
    expect(listP2).toHaveBeenCalledTimes(1);
  });
});
