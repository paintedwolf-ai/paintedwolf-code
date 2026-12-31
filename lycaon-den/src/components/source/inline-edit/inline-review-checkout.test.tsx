// @vitest-environment jsdom
import type { EditorView } from "@codemirror/view";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, expect, it, vi } from "vitest";
import { LycaonApiError, type CheckoutWriteTarget } from "../../../api/http.ts";
import { resetProjectFilesForTests } from "../../../files/documents/project-files-buffer-lifecycle.ts";
import { publishLinkedFolder, publishProjectFolders } from "../../../files/source/project-checkout-test-fixture.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import { HunkReviewPanel, type HunkReviewTarget } from "./HunkReviewPanel.tsx";
import { runEditorAction } from "./editor-action-client.ts";
import { openInlineEdit, resetInlineEditForTests } from "./inline-edit-controller.ts";
import { submitInlineEditPanel, type EditorActionContext } from "./run-editor-action.ts";

vi.mock("./editor-action-client.ts", () => ({
  editorActionOutput: () => "edits",
  runEditorAction: vi.fn(),
}));

afterEach(() => {
  cleanup();
  resetInlineEditForTests();
  resetProjectFilesForTests();
  vi.clearAllMocks();
});

const file = { projectId: "project", rootId: "root", path: "a.txt", bufferKey: "a" };

function openPanel() {
  flush(() => openInlineEdit({
    ...file, scope: { kind: "selection", startLine: 1, endLine: 1 },
    mode: { kind: "inline" }, anchor: { top: 0, left: 0, width: 300 },
  }));
}

function context(client: EditorActionContext["client"], onHunkReview: EditorActionContext["onHunkReview"]): EditorActionContext {
  return {
    ...file, client, sessionId: "session", rootLabel: "root", multiRoot: false,
    view: {} as EditorView, hostEl: null, contentSha256: null, dirty: false,
    ensureCleanDisk: async () => "proceed", onHunkReview, onError: vi.fn(),
  };
}

it("refuses an unresolved origin before reading or dispatching an edit", async () => {
  const getProjectSource = vi.fn().mockResolvedValue({ content: "before", sha256: "before", encoding: "utf-8" });
  const onReview = vi.fn();
  openPanel();
  await submitInlineEditPanel(context(stubClient({ getProjectSource }), onReview), "edit");
  expect(getProjectSource).not.toHaveBeenCalled();
  expect(runEditorAction).not.toHaveBeenCalled();
  expect(onReview).not.toHaveBeenCalled();
});

it.each(["equal", "different", "conflict"])("reviews and rejects only in the original project folder after a switch (%s)", async scenario => {
  publishProjectFolders(file.projectId, file.rootId);
  const before = "one\ntwo\nthree";
  const after = "ONE\ntwo\nTHREE";
  const linked = scenario === "different" ? "linked bytes" : after;
  const disk = { main: before, linked };
  let displayed: keyof typeof disk = "main";
  const getProjectSource = vi.fn(async (_project: string, _path: string, opts: Partial<CheckoutWriteTarget>) => {
    const content = disk[opts.checkoutTarget === "project" ? "main" : displayed];
    return { content, sha256: "sha-" + content, encoding: "utf-8" };
  });
  vi.mocked(runEditorAction).mockImplementationOnce(async () => {
    disk.main = after;
    displayed = "linked";
    publishLinkedFolder(file.projectId, file.rootId, "wt-b");
    return { actionMessageId: "action", actionOrd: 2 };
  });
  const replaceProjectSource = vi.fn(async (
    _project: string, body: { base_sha256: string; content: string }, _session: string, checkout: CheckoutWriteTarget,
  ) => {
    const key = checkout.checkoutTarget === "project" ? "main" : "linked";
    if (body.base_sha256 !== "sha-" + disk[key]) throw new LycaonApiError("Changed", 409, "source_write_conflict");
    disk[key] = body.content;
    return { sha256: "sha-" + disk[key] };
  });
  const client = stubClient({ getProjectSource, replaceProjectSource });
  const onReview = vi.fn<(target: HunkReviewTarget) => void>();
  openPanel();
  const ctx = { ...context(client, onReview), checkoutTarget: "project" as const };
  await submitInlineEditPanel(ctx, "edit");
  expect(onReview).toHaveBeenCalledOnce();
  const target = onReview.mock.calls[0]![0];
  expect(target).toMatchObject({ before, after, headSha256: "sha-" + after });
  const onRejected = vi.fn();
  render(() => <HunkReviewPanel target={target} client={client} onClose={vi.fn()} onRejected={onRejected} />);
  if (scenario === "conflict") disk.main = "newer bytes";
  flush(() => fireEvent.click(screen.getAllByTestId("hunk-review-reject")[0]!));
  await waitFor(() => {
    expect(replaceProjectSource).toHaveBeenCalledOnce();
    expect(screen.getAllByTestId("hunk-review-reject")[0]!.hasAttribute("disabled")).toBe(false);
  });
  expect(disk.linked).toBe(linked);
  expect(disk.main).toBe(scenario === "conflict" ? "newer bytes" : "one\ntwo\nTHREE");
  expect(onRejected).toHaveBeenCalledTimes(scenario === "conflict" ? 0 : 1);
  expect(screen.getAllByTestId("hunk-review-row")).toHaveLength(scenario === "conflict" ? 2 : 1);
  expect(getProjectSource).toHaveBeenCalledTimes(2);
  for (const [, , opts] of getProjectSource.mock.calls) expect(opts.checkoutTarget).toBe("project");
});

it("keeps every fallback checkout through both reads, the review and the rejection", async () => {
  const worktreeId = ["wt-a", "wt-b"];
  // The host picks the first listed checkout that has the file; only wt-b does.
  const disk = { main: "main bytes", "wt-b": "one" };
  const pick = (opts: Partial<CheckoutWriteTarget>) => [opts.worktreeId ?? []].flat().includes("wt-b") ? "wt-b" as const : "main" as const;
  const getProjectSource = vi.fn(async (_project: string, _path: string, opts: Partial<CheckoutWriteTarget>) => {
    const content = disk[pick(opts)];
    return { content, sha256: "sha-" + content, encoding: "utf-8" };
  });
  const replaceProjectSource = vi.fn(async (
    _project: string, body: { base_sha256: string; content: string }, _session: string, checkout: CheckoutWriteTarget,
  ) => {
    disk[pick(checkout)] = body.content;
    return { sha256: "sha-" + body.content };
  });
  vi.mocked(runEditorAction).mockImplementationOnce(async () => {
    disk["wt-b"] = "ONE";
    return { actionMessageId: "action", actionOrd: 2 };
  });
  const client = stubClient({ getProjectSource, replaceProjectSource });
  const onReview = vi.fn<(target: HunkReviewTarget) => void>();
  openPanel();
  await submitInlineEditPanel({ ...context(client, onReview), worktreeId }, "edit");
  const target = onReview.mock.calls[0]![0];
  expect(target).toMatchObject({ checkout: { worktreeId }, before: "one", after: "ONE" });
  render(() => <HunkReviewPanel target={target} client={client} onClose={vi.fn()} />);
  flush(() => fireEvent.click(screen.getByTestId("hunk-review-reject")));
  await waitFor(() => expect(disk).toEqual({ main: "main bytes", "wt-b": "one" }));
  const address = expect.objectContaining({ rootId: file.rootId, sessionId: "session", worktreeId });
  expect(getProjectSource.mock.calls.map(([, , opts]) => opts)).toEqual([address, address]);
  expect(replaceProjectSource).toHaveBeenCalledExactlyOnceWith(
    file.projectId, expect.objectContaining({ root_id: file.rootId, base_sha256: "sha-ONE" }), "session", { worktreeId },
  );
});
