import { afterEach, describe, expect, it, vi } from "vitest";
import { createSignal, flush } from "solid-js";
import { render, screen, waitFor, cleanup } from "@solidjs/testing-library";
import { stubFilesClient } from "../test/source-client-fixture.ts";
import { NoticeReporterProvider } from "../notices/notice-reporter.tsx";
import { FileEditDiff } from "./FileEditDiff.tsx";
import { assertNamedControl } from "../test/controls.ts";
import { foldFileEdits } from "../chat/file-edit/file-edit-fold.ts";
import type { FileEditStep } from "../chat/file-edit/file-edit-fold.ts";
import {
  registerOpenSourceProjectLookup,
  registerOpenSourceSink,
  resetOpenSourceForTests,
} from "../platform/navigation/open-source.ts";
import { diffViewerRequest, resetDiffViewerForTests } from "../platform/navigation/in-app-diff.ts";
import { resetFindControllerForTests } from "../find/find-controller.ts";
import { transcriptDisclosureKey } from "../chat/transcript/presentation/transcript-disclosure-key.ts";
import {
  listFindRevealHosts,
  resetFindRevealHostsForTests,
} from "../find/find-reveal.ts";
import {
  TranscriptViewportProvider,
  createTranscriptViewportController,
} from "../chat/stream/transcript-viewport.tsx";
import {
  RowAccordionProvider,
  createRowAccordion,
} from "../chat/transcript/presentation/row-accordion.ts";
import { fileEditPreviewFixture, singleFileEditFold } from "../test/file-edit-fixture.ts";
import { useElapsableClock } from "../test/elapse.ts";

const elapse = useElapsableClock();

const client = stubFilesClient();
const { openSourceLocation, restoreOpenSourceLocation } = vi.hoisted(() => {
  let real: typeof import("../platform/navigation/open-source.ts").openSourceLocation | undefined;
  const fn = vi.fn();
  return {
    openSourceLocation: fn,
    restoreOpenSourceLocation: (impl?: typeof real) => {
      if (impl) real = impl;
      fn.mockReset();
      if (real) fn.mockImplementation(real);
    },
  };
});
vi.mock("../platform/navigation/open-source.ts", async original => {
  const actual = await original<typeof import("../platform/navigation/open-source.ts")>();
  restoreOpenSourceLocation(actual.openSourceLocation);
  return { ...actual, openSourceLocation };
});
vi.mock("../platform/connection/app-connection.ts", async original => ({
  ...await original<typeof import("../platform/connection/app-connection.ts")>(), getLycaonClient: () => client,
}));

afterEach(() => {
  cleanup();
  restoreOpenSourceLocation();
  resetDiffViewerForTests();
  resetFindControllerForTests();
  resetOpenSourceForTests();
  resetFindRevealHostsForTests();
  document.body.replaceChildren();
});

const V1 = "one\ntwo\nthree\n";
const V2 = "one\nTWO\nthree\n";
const V3 = "one\nTWO\nthree\nfour\n";

function step(
  key: string,
  before: string | null,
  after: string,
  tool = "edit",
): FileEditStep {
  return { key, snapshot: fileEditPreviewFixture({ root_id: "r1", path: "pipeline.py", before, after }), tool };
}

function multiWriteFold() {
  return foldFileEdits([
    step("t1", V1, V2),
    step("t2", V2, V3),
    step("t3", V3, V2),
  ])[0]!;
}

describe("FileEditDiff", () => {
  it.each([true, false])("preserves following=%s when a diff opens and closes", (following) => {
    const controller = createTranscriptViewportController({ sessionId: () => "s1" });
    if (!following) controller.stopFollowing();
    render(() => (
      <TranscriptViewportProvider value={controller}>
        <FileEditDiff projectId="p1" sessionId="s1" fold={multiWriteFold()} />
      </TranscriptViewportProvider>
    ));

    flush(() => assertNamedControl(screen.getByTestId("file-edit-diff-toggle"), "button").click());
    expect(controller.following()).toBe(following);
    flush(() => assertNamedControl(screen.getByTestId("file-edit-diff-toggle"), "button").click());
    expect(controller.following()).toBe(following);
  });
  it("opens the recorded outside file while keeping its diff disclosure independent", () => {
    const roots = [{ id: "attached", path: "/repo" }];
    registerOpenSourceProjectLookup(() => ({ roots, outsideRootId: "outside" }));
    const open = vi.fn();
    registerOpenSourceSink(open);
    const snapshot = fileEditPreviewFixture({ path: "/tmp/notes.txt", before: V1, after: V2 });
    const recorded = {
      key: "t1", tool: "write", snapshot,
      navigationTarget: {
        project_id: "p1", root_id: "outside", path: "tmp/notes.txt",
        file_id: "file-1", entry_kind: "file" as const,
      },
    };
    const fold = foldFileEdits([recorded, { key: "t2", tool: "write", snapshot }])[0]!;
    render(() => <FileEditDiff projectId="p1" sessionId="s1" rootRefs={roots} fold={fold} />);

    const toggle = assertNamedControl(screen.getByTestId("file-edit-diff-toggle"), "button");
    expect(screen.queryByTestId("source-path-link")).toBeNull();
    flush(() => toggle.click());
    flush(() => assertNamedControl(screen.getByTestId("file-edit-diff-step-1"), "button").click());
    flush(() => assertNamedControl(screen.getByTestId("source-path-link"), "button").click());
    expect(open).toHaveBeenCalledWith({
      projectId: "p1", rootId: "outside", path: "tmp/notes.txt", absolutePath: "/tmp/notes.txt",
      fileId: "file-1", intent: "permanent",
    });
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
  });

  it("binds recorded outside navigationTarget even when snapshot carries outside root_id and preserves metadata in full screen", () => {
    const roots = [{ id: "attached", path: "/repo" }];
    registerOpenSourceProjectLookup(() => ({ roots, outsideRootId: "outside" }));
    const open = vi.fn();
    registerOpenSourceSink(open);
    const snapshot = fileEditPreviewFixture({ root_id: "outside", path: "tmp/notes.txt", before: V1, after: V2 });
    const fold = foldFileEdits([{
      key: "t1",
      tool: "write",
      snapshot,
      navigationTarget: {
        project_id: "p1",
        root_id: "outside",
        path: "tmp/notes.txt",
        file_id: "file-1",
        entry_kind: "file" as const,
      },
    }])[0]!;
    render(() => <FileEditDiff projectId="p1" sessionId="s1" rootRefs={roots} fold={fold} />);

    flush(() => assertNamedControl(screen.getByTestId("file-edit-diff-toggle"), "button").click());
    flush(() => assertNamedControl(screen.getByTestId("source-path-link"), "button").click());
    expect(open).toHaveBeenCalledWith({
      projectId: "p1",
      rootId: "outside",
      path: "tmp/notes.txt",
      absolutePath: "/tmp/notes.txt",
      fileId: "file-1",
      intent: "permanent",
    });

    flush(() => assertNamedControl(screen.getByRole("button", { name: "Full screen" }), "button").click());
    expect(diffViewerRequest()).toMatchObject({
      projectId: "p1",
      path: "tmp/notes.txt",
      rootId: "outside",
      fileId: "file-1",
    });
  });

  it("shows the range's stat and the write count for a path written more than once", async () => {
    render(() => <FileEditDiff projectId="p1" sessionId="s1" fold={multiWriteFold()} />);
    // Three writes; the range is one changed line.
    await waitFor(() => expect(screen.getByTestId("file-edit-diff-stat").textContent).toBe("+1−1"));
    expect(screen.getByTestId("file-edit-diff-writes").textContent).toMatch(/3/);
  });

  it("keeps the comparison it asked for when the same writes arrive as a rebuilt fold", async () => {
    const opens = vi.spyOn(client, "createSourceView");
    const reads = vi.spyOn(client, "getSourceView");
    try {
      const [fold, setFold] = createSignal(multiWriteFold());
      render(() => <FileEditDiff projectId="p1" sessionId="s1" fold={fold()} />);
      await waitFor(() => expect(screen.getByTestId("file-edit-diff-stat").textContent).toBe("+1−1"));
      const requested = opens.mock.calls.length + reads.mock.calls.length;
      setFold(multiWriteFold());
      await elapse(20);
      expect(screen.getByTestId("file-edit-diff-writes").textContent).toMatch(/3/);
      expect(opens.mock.calls.length + reads.mock.calls.length).toBe(requested);
    } finally {
      opens.mockRestore();
      reads.mockRestore();
    }
  });

  it("closes the header with its disclosure, never opens with it", () => {
    render(() => <FileEditDiff projectId="p1" sessionId="s1" fold={multiWriteFold()} />);
    const header = screen
      .getByTestId("file-edit-diff")
      .querySelector(".den-file-edit-diff-header")!;
    expect(header.lastElementChild).toBe(
      header.querySelector(".den-file-edit-diff-disclosure"),
    );
  });

  it("rotates the disclosure caret with the diff", () => {
    render(() => <FileEditDiff projectId="p1" sessionId="s1" fold={multiWriteFold()} />);
    const toggle = assertNamedControl(screen.getByTestId("file-edit-diff-toggle"), "button");
    expect(toggle.getAttribute("aria-expanded")).toBe("false");

    flush(() => toggle.click());
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
  });

  it("gives the header's empty space to the diff, not to the path", () => {
    render(() => (
      <FileEditDiff projectId="p1" sessionId="s1"
        fold={multiWriteFold()}

      />
    ));
    const header = screen
      .getByTestId("file-edit-diff")
      .querySelector(".den-file-edit-diff-header")!;
    const fill = header.querySelector(".den-file-edit-diff-fill")!;
    const path = header.querySelector(".den-source-path-plain")!;
    expect(fill).toBeTruthy();
    expect(
      path.compareDocumentPosition(fill) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it.each([
    { path: "/external/readme.md", rootId: undefined, calls: 0 },
    { path: "readme.md", rootId: "r1", calls: 1 },
  ])("opens a source only for an attached edit at $path", ({ path, rootId, calls }) => {
    const reportError = vi.fn();
    openSourceLocation.mockResolvedValue({ status: "opened-in-app" });
    const fold = singleFileEditFold("t1", fileEditPreviewFixture({
      path, root_id: rootId, before: V1, after: V2,
    }));
    render(() => (
      <NoticeReporterProvider reporter={{ reportError, publish: vi.fn() }}>
        <FileEditDiff projectId="p1" sessionId="s1" fold={fold} rootRefs={[{ id: "r1", path: "/attached" }]} />
      </NoticeReporterProvider>
    ));
    flush(() => screen.getByText(path).click());
    expect(screen.getByTestId("file-edit-diff").getAttribute("data-expanded")).toBe("true");
    flush(() => screen.queryByText("Open in Files")?.click());
    expect(openSourceLocation).toHaveBeenCalledTimes(calls);
    expect(reportError).not.toHaveBeenCalled();
  });

  it("names no writes and offers no strip for a single write", () => {
    render(() => (
      <FileEditDiff projectId="p1" sessionId="s1"
        fold={singleFileEditFold("t1", fileEditPreviewFixture({ path: "a.ts", before: V1, after: V2 }))}

      />
    ));
    expect(screen.queryByTestId("file-edit-diff-writes")).toBeNull();
    expect(screen.queryByTestId("file-edit-diff-strip")).toBeNull();
  });

  it("shows the revision strip only while the diff is open", async () => {
    render(() => <FileEditDiff projectId="p1" sessionId="s1" fold={multiWriteFold()} />);
    const card = screen.getByTestId("file-edit-diff");
    expect(screen.queryByTestId("file-edit-diff-strip")).toBeNull();

    flush(() => assertNamedControl(screen.getByTestId("file-edit-diff-toggle"), "button").click());
    expect(card.getAttribute("data-expanded")).toBe("true");
    expect(screen.getByTestId("file-edit-diff-strip")).toBeTruthy();

    const secondEdit = assertNamedControl(screen.getByTestId("file-edit-diff-step-2"), "button");
    flush(() => secondEdit.click());
    expect(secondEdit.getAttribute("aria-pressed")).toBe("true");
    // Write 2 added a line; the range did not.
    expect(screen.getByTestId("file-edit-diff-stat").textContent).toBe("+1−0");

    const net = assertNamedControl(screen.getByTestId("file-edit-diff-net"), "button");
    flush(() => net.click());
    expect(net.getAttribute("aria-pressed")).toBe("true");
    await waitFor(() => expect(screen.getByTestId("file-edit-diff-stat").textContent).toBe("+1−1"));
  });

  it("hides the strip with the diff it belongs to", () => {
    render(() => <FileEditDiff projectId="p1" sessionId="s1" fold={multiWriteFold()} />);
    flush(() => assertNamedControl(screen.getByTestId("file-edit-diff-toggle"), "button").click());
    expect(screen.getByTestId("file-edit-diff-strip")).toBeTruthy();

    flush(() => assertNamedControl(screen.getByTestId("file-edit-diff-toggle"), "button").click());
    expect(
      screen.getByTestId("file-edit-diff").getAttribute("data-expanded"),
    ).toBe("false");
    expect(screen.queryByTestId("file-edit-diff-strip")).toBeNull();
    expect(screen.getByTestId("file-edit-diff-writes").textContent).toMatch(/3/);
  });

  it("keeps a card whose writes cancelled out, and says so", () => {
    const fold = foldFileEdits([step("t1", V1, V2), step("t2", V2, V1)])[0]!;
    render(() => <FileEditDiff projectId="p1" sessionId="s1" fold={fold} />);
    expect(screen.getByTestId("file-edit-diff-stat").textContent).toBe(
      "no net change",
    );
    expect(screen.getByTestId("file-edit-diff-writes").textContent).toMatch(/2/);
  });

  it("registers find under the fold, so two cards on one path do not share an id", () => {
    render(() => (
      <>
        <FileEditDiff projectId="p1" sessionId="s1"
          fold={foldFileEdits([step("t1", V1, V2)])[0]!}
          disclosureKey={transcriptDisclosureKey.diffFile("t1")}
        />
        <FileEditDiff projectId="p1" sessionId="s1"
          fold={foldFileEdits([step("t9", V2, V3)])[0]!}
          disclosureKey={transcriptDisclosureKey.diffFile("t9")}
        />
      </>
    ));
    const ids = listFindRevealHosts().map((host) => host.id);
    expect(ids).toHaveLength(2);
    expect(new Set(ids).size).toBe(2);
    expect(listFindRevealHosts().map(host => host.hostEl()?.closest("[data-disclosure-key]")?.getAttribute("data-disclosure-key")).sort()).toEqual([transcriptDisclosureKey.diffFile("t1"), transcriptDisclosureKey.diffFile("t9")]);
  });

  it("shows a new file as file details, a deleted file as removed details, and an edit as a diff", async () => {
    render(() => (
      <>
        <FileEditDiff projectId="p1" sessionId="s1"
          fold={singleFileEditFold("t1", fileEditPreviewFixture({ path: "new.py", before: null, after: V1 }))}
        />
        <FileEditDiff projectId="p1" sessionId="s1"
          fold={singleFileEditFold("t2", fileEditPreviewFixture({ path: "old.py", before: V1, after: V2 }))}
        />
        <FileEditDiff projectId="p1" sessionId="s1"
          fold={singleFileEditFold("t3", fileEditPreviewFixture({ path: "gone.py", before: V1, after: "", deleted: true }))}
        />
      </>
    ));
    const card = (path: string) => document.querySelector<HTMLElement>(`.den-file-edit-diff[data-path="${path}"]`)!;
    flush(() => {
      for (const path of ["new.py", "old.py", "gone.py"]) {
        assertNamedControl(card(path).querySelector<HTMLElement>('[data-testid="file-edit-diff-toggle"]')!, "button").click();
      }
    });
    // Loaded rows carry their source row; a range placeholder does not.
    const rows = (path: string) => [...card(path).querySelectorAll<HTMLElement>(".cm-den-reader .cm-line[data-source-row]")];
    await waitFor(() => {
      expect(card("new.py").querySelector('[data-testid="file-edit-diff-details"]')).toBeTruthy();
      expect(rows("old.py")).toHaveLength(4);
      expect(card("gone.py").querySelector('[data-testid="file-edit-diff-details"]')).toBeTruthy();
    });
    expect(rows("new.py")).toHaveLength(0);
    expect(rows("gone.py")).toHaveLength(0);
    expect(card("new.py").querySelector('[data-testid="source-change-chip"]')?.getAttribute("data-tone")).toBe("positive");
    expect(card("new.py").querySelector(".den-file-edit-diff-details-badge")?.getAttribute("data-change")).toBe("added");
    expect(card("new.py").querySelector(".den-file-edit-diff-details-lines")?.textContent).toMatch(/^3 lines/);

    const classes = (path: string) => rows(path).map(line => line.className).join(" | ");
    expect(classes("old.py")).toMatch(/cm-den-reader-(add|delete)/);
    expect(card("old.py").querySelector('[data-testid="source-change-chip"]')).toBeNull();
    expect(card("old.py").querySelector('[data-testid="file-edit-diff-details"]')).toBeNull();

    expect(card("gone.py").querySelector('[data-testid="source-change-chip"]')?.getAttribute("data-tone")).toBe("danger");
    expect(card("gone.py").querySelector(".den-source-path-plain")?.getAttribute("data-file-change")).toBe("deleted");
    expect(card("gone.py").querySelector(".den-file-edit-diff-details-badge")?.getAttribute("data-change")).toBe("deleted");
    expect(card("gone.py").querySelector(".den-file-edit-diff-details-lines")?.textContent).toMatch(/^3 lines/);
  });

  it("reverses an in-flight close instead of ignoring the click", () => {
    render(() => <FileEditDiff projectId="p1" sessionId="s1" fold={multiWriteFold()} />);
    const card = screen.getByTestId("file-edit-diff");
    const animations: Animation[] = [];
    card.animate = vi.fn(() => {
      const anim = { cancel: vi.fn(), onfinish: null } as unknown as Animation;
      animations.push(anim);
      return anim;
    });
    Object.defineProperty(card, "scrollHeight", { value: 200, configurable: true });

    const showButton = assertNamedControl(screen.getByTestId("file-edit-diff-toggle"), "button");
    flush(() => showButton.click());
    expect(card.getAttribute("data-expanded")).toBe("true");

    const collapseButton = assertNamedControl(screen.getByTestId("file-edit-diff-toggle"), "button");
    flush(() => collapseButton.click());

    expect(animations).toHaveLength(2);

    // Reverses in-flight close.
    flush(() => collapseButton.click());

    expect(animations).toHaveLength(3);
    expect(animations[1]!.cancel).toHaveBeenCalled();
  });

  it("opens on mount when row accordion held the row open even when chrome is row", () => {
    const accordion = createRowAccordion();
    const fold = multiWriteFold();
    accordion.recordOpen?.(fold.key, true);
    render(() => (
      <RowAccordionProvider value={accordion}>
        <FileEditDiff
          projectId="p1"
          sessionId="s1"
          fold={fold}
          chrome="row"
        />
      </RowAccordionProvider>
    ));
    expect(screen.getByTestId("file-edit-diff").getAttribute("data-expanded")).toBe("true");
  });
});
