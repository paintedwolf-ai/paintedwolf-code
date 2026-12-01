import { flush } from "solid-js";
import { disclosureToggle, isDisclosureOpen, expectSameCollapsedFace } from "../../test/transcript-disclosure-fixture.ts";
import { stubFilesClient } from "../../test/source-client-fixture.ts";
import { fileEditPreviewFixture } from "../../test/file-edit-fixture.ts";
import { assertNamedControl } from "../../test/controls.ts";
import { afterEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor } from "@solidjs/testing-library";
import { diffGroupFileLabel, TranscriptDiffGroup } from "./TranscriptDiffGroup.tsx";
import { foldFileEdits } from "../../chat/file-edit/file-edit-fold.ts";
import type { FileEditStep } from "../../chat/file-edit/file-edit-fold.ts";
import { clearTranscriptEntryMemory } from "../../chat/transcript/presentation/transcript-entry.ts";
import { resetFindRevealHostsForTests } from "../../find/find-reveal.ts";
import { resetFindControllerForTests } from "../../find/find-controller.ts";
import { createTranscriptDisclosureStore, TranscriptDisclosureProvider } from "../../chat/transcript/presentation/disclosure-state.tsx";
import { transcriptDisclosureKey } from "../../chat/transcript/presentation/transcript-disclosure-key.ts";

const client = stubFilesClient();
vi.mock("../../platform/connection/app-connection.ts", async original => ({
  ...await original<typeof import("../../platform/connection/app-connection.ts")>(), getLycaonClient: () => client,
}));

afterEach(() => {
  clearTranscriptEntryMemory();
  resetFindControllerForTests();
  resetFindRevealHostsForTests();
  document.body.replaceChildren();
});

function step(
  key: string,
  path: string,
  before: string | null,
  after: string,
): FileEditStep {
  return { key, snapshot: fileEditPreviewFixture({ path, before, after, root_id: "root-1" }), tool: "edit" };
}

const RUN = [
  step("t1", "src/pipeline.py", "one\n", "two\n"),
  step("t2", "src/cli.py", "a\n", "b\nc\n"),
  step("t3", "src/pipeline.py", "two\n", "three\nfour\n"),
  step("t4", "tests/test_cli.py", null, "x\ny\nz\n"),
];

function renderGroup() {
  const folds = foldFileEdits(RUN);
  return render(() => (
    <TranscriptDiffGroup
      folds={folds}
      layout="chat"
      sessionId="s1"
      entryKey="group-1"
      projectId="project"
    />
  ));
}

function diffToggle(path: string) {
  const row = screen
    .getAllByTestId("file-edit-diff")
    .find((row) => row.getAttribute("data-path") === path);
  if (!row) throw new Error(`no diff row for ${path}`);
  return assertNamedControl(
    row.querySelector<HTMLElement>('[data-testid="file-edit-diff-toggle"]')!,
    "button",
  );
}

describe("diffGroupFileLabel", () => {
  it.each([
    [1, 0, "1 file changed"],
    [3, 0, "3 files changed"],
    [64, 1, "64 files changed, 1 more change in Review"],
    [2, 7, "2 files changed, 7 more changes in Review"],
    [0, 1, "1 change in Review"],
    [0, 4, "4 changes in Review"],
  ])("names %s shown files and %s omitted changes", (files, omitted, label) => {
    expect(diffGroupFileLabel(files, omitted)).toBe(label);
  });
});

describe("TranscriptDiffGroup", () => {
  it.each([1, 3])("retains each child choice when a %s-file group remounts", (count) => {
    const store = createTranscriptDisclosureStore();
    const folds = foldFileEdits(RUN).slice(0, count);
    const mount = () => render(() => <TranscriptDisclosureProvider value={store}>
      <TranscriptDiffGroup folds={folds} layout="chat" entryKey="held-group" />
    </TranscriptDisclosureProvider>);
    let view = mount();
    flush(() => disclosureToggle(screen.getByTestId("diff-group")).click());
    const chosen = folds.at(-1)!;
    if (count > 1) flush(() => diffToggle(chosen.path).click());
    expect(store.isOpen(transcriptDisclosureKey.diffFile(chosen.key))).toBe(true);
    view.unmount();
    view = mount();
    expect(isDisclosureOpen(screen.getByTestId("diff-group"))).toBe(true);
    expect(diffToggle(chosen.path)).toBeTruthy();
    flush(() => diffToggle(chosen.path).click());
    view.unmount();
    mount();
    expect(diffToggle(chosen.path)).toBeTruthy();
    expect(store.isOpen(transcriptDisclosureKey.diffFile(chosen.key))).toBe(false);
  });

  it("leaves the tool row that wrote a file to its own state", () => {
    const store = createTranscriptDisclosureStore();
    const folds = foldFileEdits(RUN);
    render(() => <TranscriptDisclosureProvider value={store}>
      <TranscriptDiffGroup folds={folds} layout="chat" entryKey="shared-group" />
    </TranscriptDisclosureProvider>);
    flush(() => disclosureToggle(screen.getByTestId("diff-group")).click());
    // A fold is keyed by the first write to its file, which is also that write's tool row.
    const writer = transcriptDisclosureKey.tool(folds[0]!.key);
    store.setUserOpen(writer, true);
    expect(store.isOpen(writer)).toBe(true);
    expect(store.isOpen(transcriptDisclosureKey.diffFile(folds[0]!.key))).toBe(false);
  });

  it("opens the sole diff when its group is opened", () => {
    render(() => (
      <TranscriptDiffGroup
        folds={foldFileEdits([RUN[0]!])}
        layout="chat"
        sessionId="s1"
        entryKey="single-diff"
      />
    ));

    const group = screen.getByTestId("diff-group") as HTMLElement;
    expect(isDisclosureOpen(group)).toBe(false);
    expect(group.getAttribute("data-files")).toBe("1");
    expect(disclosureToggle(group)?.getAttribute("aria-label")).toBe(
      "1 file changed, 1 added, 1 removed, 1 write",
    );
    expect(screen.queryAllByTestId("file-edit-diff")).toHaveLength(0);

    flush(() => disclosureToggle(group).click());
    expect(isDisclosureOpen(group)).toBe(true);
    expect(screen.getAllByTestId("file-edit-diff")).toHaveLength(1);
    expect(screen.getByTestId("file-edit-diff").getAttribute("data-expanded")).toBe(
      "true",
    );
  });

  it("summarizes net changes across the group", async () => {
    renderGroup();
    const group = screen.getByTestId("diff-group");
    expect(group.getAttribute("data-files")).toBe("3");
    expect(screen.getByTestId("diff-group-files").textContent).toContain("3");
    // pipeline +2 −1, cli +2 −1, new test file +3 −0.
    await screen.findByTestId("diff-group-net");
    expect(screen.getByTestId("diff-group-net").textContent).toContain("−2");
    expect(screen.getByTestId("diff-group-writes").textContent).toContain("4");
  });

  it("loads net totals while collapsed", async () => {
    renderGroup();
    const group = screen.getByTestId("diff-group") as HTMLElement;
    expect(isDisclosureOpen(group)).toBe(false);
    await waitFor(() => expect(disclosureToggle(group)?.getAttribute("aria-label")).toBe(
      "3 files changed, 7 added, 2 removed, 4 writes",
    ));
  });

  it("leaves rows collapsed when a group has multiple diffs", () => {
    renderGroup();
    const group = screen.getByTestId("diff-group") as HTMLElement;

    flush(() => disclosureToggle(group).click());
    expect(isDisclosureOpen(group)).toBe(true);
    expect(
      screen
        .getAllByTestId("file-edit-diff")
        .map((row) => row.getAttribute("data-expanded")),
    ).toEqual(["false", "false", "false"]);
  });

  it("lists files in first-touch order, one row each", () => {
    renderGroup();
    flush(() => disclosureToggle(screen.getByTestId("diff-group")).click());
    const paths = screen
      .getAllByTestId("file-edit-diff")
      .map((row) => row.getAttribute("data-path"));
    expect(paths).toEqual(["src/pipeline.py", "src/cli.py", "tests/test_cli.py"]);
  });

  it("gives every row the manifest chrome, closed and unopened", () => {
    renderGroup();
    flush(() => disclosureToggle(screen.getByTestId("diff-group")).click());
    for (const row of screen.getAllByTestId("file-edit-diff")) {
      expect(row.getAttribute("data-chrome")).toBe("row");
      expect(row.getAttribute("data-expanded")).toBe("false");
      expect(row.querySelector(".den-row-mark")).toBeTruthy();
    }
  });

  it("keeps every disclosure on the right — group caret and row marks alike", () => {
    renderGroup();
    flush(() => disclosureToggle(screen.getByTestId("diff-group")).click());
    const summary = screen
      .getByTestId("diff-group")
      .querySelector(":scope > .den-transcript-disclosure-header")!;
    expect(summary.lastElementChild?.className).toContain(
      "den-disclosure-chevron",
    );
    for (const row of screen.getAllByTestId("file-edit-diff")) {
      const header = row.querySelector(".den-file-edit-diff-header")!;
      expect(header.lastElementChild?.querySelector(".den-row-mark")).toBeTruthy();
    }
  });

  it("opens one diff at a time", () => {
    renderGroup();
    flush(() => disclosureToggle(screen.getByTestId("diff-group")).click());
    const rows = () => screen.getAllByTestId("file-edit-diff");
    const openState = () =>
      rows().map((row) => row.getAttribute("data-expanded"));

    flush(() => diffToggle("src/pipeline.py").click());
    expect(openState()).toEqual(["true", "false", "false"]);

    flush(() => diffToggle("tests/test_cli.py").click());
    expect(openState()).toEqual(["false", "false", "true"]);

    flush(() => diffToggle("tests/test_cli.py").click());
    expect(openState()).toEqual(["false", "false", "false"]);
  });

  it("keeps every row's own way into Files once it is open", () => {
    const folds = foldFileEdits(RUN);
    render(() => (
      <TranscriptDiffGroup
        folds={folds}
        layout="chat"
        sessionId="s1"
        projectId="p1"
        entryKey="group-2"
      />
    ));
    expect(screen.queryAllByTestId("source-path-link")).toEqual([]);
    flush(() => disclosureToggle(screen.getByTestId("diff-group")).click());
    const opened = ["src/pipeline.py", "src/cli.py", "tests/test_cli.py"].map((path) => {
      flush(() => diffToggle(path).click());
      const link = screen.getByTestId("source-path-link");
      return [link.textContent, link.getAttribute("data-den-source-path")];
    });
    expect(opened).toEqual([
      ["Open in Files", "src/pipeline.py"],
      ["Open in Files", "src/cli.py"],
      ["Open in Files", "tests/test_cli.py"],
    ]);
  });

  it("toggles a diff from its path either way", () => {
    renderGroup();
    flush(() => disclosureToggle(screen.getByTestId("diff-group")).click());
    const row = screen.getAllByTestId("file-edit-diff")[0]!;
    const path = row.querySelector<HTMLElement>(".den-file-edit-diff-header .den-source-path-plain")!;
    expect(path.textContent).toContain("pipeline.py");
    flush(() => path.click());
    expect(row.getAttribute("data-expanded")).toBe("true");
    flush(() => path.click());
    expect(row.getAttribute("data-expanded")).toBe("false");
  });

  it("toggles from anywhere else on the row", () => {
    renderGroup();
    flush(() => disclosureToggle(screen.getByTestId("diff-group")).click());
    const row = screen.getAllByTestId("file-edit-diff")[1]!;
    flush(() => row.querySelector<HTMLElement>(".den-file-edit-diff-header")!.click());
    expect(row.getAttribute("data-expanded")).toBe("true");
  });

  it("re-opens the sole diff when its group is collapsed and re-opened", () => {
    render(() => (
      <TranscriptDiffGroup
        folds={foldFileEdits([RUN[0]!])}
        layout="chat"
        sessionId="s1"
        entryKey="single-diff-reopen"
      />
    ));

    const group = screen.getByTestId("diff-group") as HTMLElement;
    const summary = disclosureToggle(group);

    flush(() => summary.click());
    expect(isDisclosureOpen(group)).toBe(true);
    expect(screen.getByTestId("file-edit-diff").getAttribute("data-expanded")).toBe("true");

    flush(() => summary.click());
    expect(isDisclosureOpen(group)).toBe(false);

    flush(() => summary.click());
    expect(isDisclosureOpen(group)).toBe(true);
    expect(screen.getByTestId("file-edit-diff").getAttribute("data-expanded")).toBe("true");
  });
});

describe("TranscriptDiffGroup under the WebKitGTK AT-SPI workaround", () => {
  it("shows the same collapsed summary, net totals included", async () => {
    await expectSameCollapsedFace(() => {
      const view = renderGroup();
      return { card: () => view.container.querySelector('[data-testid="diff-group"]'), unmount: view.unmount };
    }, (face) => !face.includes("pending"));
  });
});
