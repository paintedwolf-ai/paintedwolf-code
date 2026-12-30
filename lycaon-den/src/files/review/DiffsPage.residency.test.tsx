import { cleanup, render, screen, waitFor, within } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { SourceWalkResponse } from "../../api/types.ts";
import { invokeCommand } from "../../shortcuts/dispatcher.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { stubFilesClient, type ComparisonLoader } from "../../test/source-client-fixture.ts";
import { sourceReaderFixture } from "../../test/source-reader-fixture.ts";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import type { ResidentPresence } from "../../ui/resident-surfaces.ts";
import { walkEffectFixture } from "../walk/walk-fixtures.ts";
import { resetScopeResolutionForTests } from "../tree/scope-resolution.ts";
import { DiffsPage } from "./DiffsPage.tsx";
import type { DiffsAddress } from "./diffs-address.ts";
import { resetGitDiffsForTests } from "./git-diffs.ts";
import { resetFilesStagePaneForTests } from "./review-pane.ts";
import { invalidateTurnDiffs, resetTurnDiffsForTests } from "./turn-diffs.ts";

const TURN: DiffsAddress = { kind: "turn", sessionId: "s1", turn: 4, messageId: "s1-user-4" };

function file(path: string): SourceWalkResponse["files"][number] {
  return {
    file_id: `file-${path}`, root_id: "r1", path,
    changed_since_presented: false, unpresented_agent_effects: 0,
    tip: { state: "content", sha256: "tip" }, head_match: "unknown",
    effects: [{ ...walkEffectFixture(`${path}-1`, 4, 1), file_id: `file-${path}`, path }],
  };
}

const client = () => stubFilesClient({
  listProjectSourceWalk: async (_projectId: string, opts?: { baseline?: string }) => ({
    baseline: opts?.baseline ?? "presentation",
    files: [file("a.go"), file("b.go")], turns: [], commands: [], git_changes: [],
    commit_available: true,
  }),
  readComparison: (async () => ({
    in_range: true, location_changed: false,
    before: { state: "content", size_bytes: 4, availability: "available", content: "old\n" },
    after: { state: "content", size_bytes: 4, availability: "available", content: "new\n" },
  })) as ComparisonLoader,
});

afterEach(() => {
  cleanup();
  resetTurnDiffsForTests();
  resetGitDiffsForTests();
  resetScopeResolutionForTests();
  resetFilesStagePaneForTests();
});

/** Two mounted diffs pages; `shown` names the one on display, the other prepares behind it. */
async function mountPair(order: readonly ["a" | "b", "a" | "b"], shown: () => "a" | "b") {
  const presence = (id: "a" | "b"): ResidentPresence => (shown() === id ? "active" : "pending");
  const page = (id: "a" | "b") => (
    <ResidentPresenceProvider presence={presence(id)}>
      <div data-testid={`page-${id}`}>
        <DiffsPage projectId="p1" client={client()} address={TURN} onWalkTurn={() => {}} />
      </div>
    </ResidentPresenceProvider>
  );
  render(() => <>{page(order[0])}{page(order[1])}</>);
  const fold = async (id: "a" | "b") => within(screen.getByTestId(`page-${id}`)).findByTestId("diffs-page-fold");
  return { a: await fold("a"), b: await fold("b") };
}

const RULE = "A retained diffs page answered a page command. Only the page on display may register " +
  "files.diff* handlers; gate their registration on useResidentPresence() === \"active\".";

describe("diffs page command routing", () => {
  for (const order of [["a", "b"], ["b", "a"]] as const) {
    it(`routes page commands to the displayed page when ${order[0]} mounts first`, async () => {
      const { a, b } = await mountPair(order, () => "a");
      const before = b.textContent;

      invokeCommand("files.diffToggleCollapse");

      await waitFor(() => expect(a.textContent, RULE).toBe("Expand all"));
      expect(b.textContent, RULE).toBe(before);
    });
  }

  it("moves page commands with the display", async () => {
    const [shown, setShown] = createSignal<"a" | "b">("b");
    const { a, b } = await mountPair(["a", "b"], shown);
    setShown("a");
    flush();
    const before = b.textContent;

    invokeCommand("files.diffToggleCollapse");

    await waitFor(() => expect(a.textContent, RULE).toBe("Expand all"));
    expect(b.textContent, RULE).toBe(before);
  });

  it("revalidates mutable turn pages on activation while keeping immutable git pages cached", async () => {
    const GIT: DiffsAddress = {
      kind: "git", rootId: "r1", spec: "a1b2c3d", label: "a1b2c3d Commit",
      beforeCommit: "b".repeat(40), afterCommit: "a1b2c3d".padEnd(40, "0"),
    };
    let turnFiles = [file("a.go")];
    const listProjectSourceWalk = vi.fn(async (_projectId: string, opts?: { baseline?: string }) => ({
      baseline: opts?.baseline ?? "presentation",
      files: turnFiles, turns: [], commands: [], git_changes: [],
      commit_available: true,
    }));
    const turnClient = stubFilesClient({
      listProjectSourceWalk,
      readComparison: (async () => ({
        in_range: true, location_changed: false,
        before: { state: "content", size_bytes: 4, availability: "available", content: "old\n" },
        after: { state: "content", size_bytes: 4, availability: "available", content: "new\n" },
      })) as ComparisonLoader,
    });

    const reader = sourceReaderFixture(async () => ({
      in_range: true, location_changed: false,
      before: { state: "content", size_bytes: 4, availability: "available", content: "old\n" },
      after: { state: "content", size_bytes: 4, availability: "available", content: "new\n" },
    }));
    const getProjectSourceRevisionReview = vi.fn(async () => ({
      root_id: "r1", before_commit: GIT.beforeCommit, after_commit: GIT.afterCommit,
      files: [{
        path: "a.go", before_path: "a.go", op: "write" as const, before_mode: "100644", after_mode: "100644",
        before_oid: "1".repeat(40), after_oid: "2".repeat(40), insertions: 1, deletions: 1, binary: false,
      }], files_total: 1, insertions: 1, deletions: 1,
    }));
    const gitClient = stubClient({ ...reader.methods, getProjectSourceRevisionReview });

    const [presence, setPresence] = createSignal<ResidentPresence>("active");
    render(() => (
      <ResidentPresenceProvider presence={presence()}>
        <div data-testid="turn-resident">
          <DiffsPage projectId="p1" client={turnClient} address={TURN} onWalkTurn={() => {}} />
        </div>
        <div data-testid="git-resident">
          <DiffsPage projectId="p1" client={gitClient} address={GIT} />
        </div>
      </ResidentPresenceProvider>
    ));

    await waitFor(() => expect(listProjectSourceWalk).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(getProjectSourceRevisionReview).toHaveBeenCalledTimes(1));

    // Idle both resident pages, invalidate caches as if source moved while idle, then reactivate.
    setPresence("idle");
    flush();
    turnFiles = [file("a.go"), file("b.go")];
    invalidateTurnDiffs("p1");
    resetGitDiffsForTests();
    setPresence("active");
    flush();

    // Mutable turn page revalidates on activation and displays the new file; immutable git page stays cached.
    await waitFor(() => expect(listProjectSourceWalk).toHaveBeenCalledTimes(2));
    await waitFor(() => {
      expect(within(screen.getByTestId("turn-resident")).getByTestId("diffs-page").textContent).toContain("b.go");
    });
    expect(getProjectSourceRevisionReview).toHaveBeenCalledTimes(1);
  });
});
