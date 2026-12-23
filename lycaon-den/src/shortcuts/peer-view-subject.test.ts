import { describe, expect, it } from "vitest";
import { CONTEXT_NAV_CATALOG } from "../../shared/shell-vocabulary.generated.ts";
import type { ItemWindowView } from "../platform/windows/item-windows.ts";
import { peersForSubject, peerWindowsForSubject, resolvePeerOpenSubject, type PeerOpenSubject, type PeerSubjectFacts } from "./peer-view-subject.ts";

const SUBJECT: PeerOpenSubject = {
  kind: "file",
  projectId: "p1",
  rootId: "r1",
  path: "src/a.ts",
  title: "a.ts",
};

const fileView = (label: string, viewNumber: number, path = "src/a.ts"): ItemWindowView => ({
  label,
  title: path.split("/").pop()!,
  viewNumber,
  kind: "file",
  projectId: "p1",
  rootId: "r1",
  path,
});

const VIEWS = [fileView("file:x:2", 2), fileView("file:x:3", 3), fileView("file:y:4", 4, "src/b.ts")];

describe("peer subject identity", () => {
  it("routes every stage to its own project peers even when titles collide", () => {
    const views = ["p1", "p2"].flatMap((projectId) =>
      CONTEXT_NAV_CATALOG.map((stageId, index): ItemWindowView => ({
        label: `${projectId}:${stageId}`,
        title: "Shared",
        viewNumber: index + 1,
        kind: "context",
        projectId,
        stageId,
      })),
    );
    const facts: PeerSubjectFacts = {
      windowSubject: null,
      projectId: "p1",
      session: { sessionId: "s1", title: "Shared" },
      contextStage: null,
      contextTitle: "Shared",
      activeFile: null,
      splitFocusRegion: "stage",
      splitLive: true,
    };
    expect(resolvePeerOpenSubject({ ...facts, session: null })).toBeNull();
    for (const contextStage of CONTEXT_NAV_CATALOG) {
      const stage = resolvePeerOpenSubject({ ...facts, contextStage });
      expect(peersForSubject(views, stage).map((view) => view.label)).toEqual([`p1:${contextStage}`]);
      const chat = resolvePeerOpenSubject({ ...facts, contextStage, splitFocusRegion: "chat" });
      expect(chat).toMatchObject({ kind: "session", projectId: "p1", sessionId: "s1" });
      expect(peersForSubject(views, chat)).toEqual([]);
    }
  });
});

describe("peerWindowsForSubject", () => {
  it("lists other windows for the subject from the main window", () => {
    const windows = peerWindowsForSubject(VIEWS, SUBJECT, {
      selfClientId: "window:main",
      mainPresents: true,
    });
    expect(windows.map((window) => window.label)).toEqual(["Window 2", "Window 3"]);
  });

  it("leaves out the current peer window and leads with the main window", () => {
    const windows = peerWindowsForSubject(VIEWS, SUBJECT, {
      selfClientId: "window:file:x:2",
      mainPresents: true,
    });
    expect(windows.map((window) => [window.label, window.nativeLabel, window.title])).toEqual([
      ["Main window", "main", "a.ts"],
      ["Window 3", "file:x:3", "a.ts"],
    ]);
  });

  it("omits the main window when it does not present the subject", () => {
    const windows = peerWindowsForSubject(VIEWS, SUBJECT, {
      selfClientId: "window:file:x:2",
      mainPresents: false,
    });
    expect(windows.map((window) => window.label)).toEqual(["Window 3"]);
  });
});
