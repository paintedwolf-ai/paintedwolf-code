import { flush } from "solid-js";
import type { CheckoutWriteTarget } from "../../../api/http.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import { HunkReviewPanel, type HunkReviewTarget } from "./HunkReviewPanel.tsx";

const target: HunkReviewTarget = {
  projectId: "project-1",
  sessionId: "session-1",
  rootId: "root-1",
  checkout: { checkoutTarget: "project" },
  path: "src/file.ts",
  before: "one\ntwo\nthree",
  after: "ONE\ntwo\nTHREE",
  headSha256: "head-1",
  encoding: "utf-8",
};

afterEach(cleanup);

describe("HunkReviewPanel", () => {
  it("accepts individual hunks and closes after the final decision", () => {
    const onClose = vi.fn();
    const replaceProjectSource = vi.fn();
    render(() => (
      <HunkReviewPanel
        client={stubClient({ replaceProjectSource })}
        target={target}
        onClose={onClose}
      />
    ));

    expect(screen.getAllByTestId("hunk-review-row")).toHaveLength(2);
    flush(() => fireEvent.click(screen.getAllByTestId("hunk-review-accept")[0]!));
    expect(screen.getAllByTestId("hunk-review-row")).toHaveLength(1);
    expect(replaceProjectSource).not.toHaveBeenCalled();
    flush(() => fireEvent.click(screen.getByTestId("hunk-review-accept")));
    expect(onClose).toHaveBeenCalledOnce();
  });

  it("chains SHA-guarded rejections without adding a final newline", async () => {
    const shiftingTarget = {
      ...target,
      before: "zero\none\ntwo\nthree",
      after: "ONE\ntwo\nTHREE",
    };
    const replaceProjectSource = vi.fn()
      .mockResolvedValueOnce({ sha256: "head-2" })
      .mockResolvedValueOnce({ sha256: "head-3" });
    const onClose = vi.fn();
    render(() => (
      <HunkReviewPanel
        client={stubClient({ replaceProjectSource })}
        target={shiftingTarget}
        onClose={onClose}
      />
    ));

    flush(() => fireEvent.click(screen.getAllByTestId("hunk-review-reject")[0]!));
    await waitFor(() => {
      expect(replaceProjectSource).toHaveBeenCalledTimes(1);
      expect(screen.getAllByTestId("hunk-review-row")).toHaveLength(1);
    });
    expect(replaceProjectSource.mock.calls[0]![1]).toMatchObject({
      content: "zero\none\ntwo\nTHREE",
      base_sha256: "head-1",
    });

    flush(() => fireEvent.click(screen.getByTestId("hunk-review-reject")));
    await waitFor(() => {
      expect(replaceProjectSource).toHaveBeenCalledTimes(2);
      expect(onClose).toHaveBeenCalledOnce();
    });
    expect(replaceProjectSource.mock.calls[1]![1]).toMatchObject({
      content: shiftingTarget.before,
      base_sha256: "head-2",
    });
  });

  it.each([
    { label: "distinct bytes", mainInitial: "main-one\nmain-two\nmain-three", mainSha: "sha-main-1" },
    { label: "equal bytes", mainInitial: "ONE\ntwo\nTHREE", mainSha: "sha-wt-1" },
  ])(
    "rejects hunks only in the target checkout when two checkouts share a path ($label)",
    async ({ mainInitial, mainSha }) => {
      const checkouts = new Map<string, { content: string; sha256: string }>([
        ["main", { content: mainInitial, sha256: mainSha }],
        ["wt-b", { content: "ONE\ntwo\nTHREE", sha256: "sha-wt-1" }],
      ]);
      let seq = 1;
      const replaceProjectSource = vi.fn(async (
        _projectId: string,
        body: { content: string; base_sha256: string },
        _sessionId: string | undefined,
        checkout: CheckoutWriteTarget,
      ) => {
        const key = typeof checkout.worktreeId === "string" ? checkout.worktreeId : "main";
        const current = checkouts.get(key)!;
        if (current.sha256 !== body.base_sha256) {
          throw new Error(`SHA mismatch on ${key}: expected ${current.sha256}, got ${body.base_sha256}`);
        }
        seq += 1;
        const nextSha = `sha-${key}-${seq}`;
        checkouts.set(key, { content: body.content, sha256: nextSha });
        return { sha256: nextSha, size_bytes: body.content.length };
      });
      const onClose = vi.fn();
      const wtTarget: HunkReviewTarget = {
        ...target,
        checkout: { worktreeId: "wt-b" },
        before: "zero\none\ntwo\nthree",
        after: "ONE\ntwo\nTHREE",
        headSha256: "sha-wt-1",
      };

      render(() => (
        <HunkReviewPanel
          client={stubClient({ replaceProjectSource })}
          target={wtTarget}
          onClose={onClose}
        />
      ));

      flush(() => fireEvent.click(screen.getAllByTestId("hunk-review-reject")[0]!));
      await waitFor(() => {
        expect(replaceProjectSource).toHaveBeenCalledTimes(1);
        expect(screen.getAllByTestId("hunk-review-row")).toHaveLength(1);
      });
      expect(checkouts.get("wt-b")?.content).toBe("zero\none\ntwo\nTHREE");
      expect(checkouts.get("main")?.content).toBe(mainInitial);

      flush(() => fireEvent.click(screen.getByTestId("hunk-review-reject")));
      await waitFor(() => {
        expect(replaceProjectSource).toHaveBeenCalledTimes(2);
        expect(onClose).toHaveBeenCalledOnce();
      });
      expect(checkouts.get("wt-b")?.content).toBe("zero\none\ntwo\nthree");
      expect(checkouts.get("main")?.content).toBe(mainInitial);
    },
  );
});
