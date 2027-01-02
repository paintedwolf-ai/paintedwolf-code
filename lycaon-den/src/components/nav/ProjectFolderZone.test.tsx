import { createSignal, flush } from "solid-js";
import { assertNamedControl } from "../../test/controls.ts";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import { ProjectFolderZone } from "./ProjectFolderZone.tsx";
import type { ProjectPromotion, ProjectRoot } from "../../api/types.ts";

const roots: ProjectRoot[] = [
  {
    id: "root-a",
    path: "/Users/me/proj",
    label: "proj",
    is_primary: true,
    added_at: "2025-01-01T00:00:00Z",
    kind: "attached",
  },
];

vi.mock("../project-path-menu-items.ts", async (importOriginal) => {
  const actual =
    await importOriginal<typeof import("../project-path-menu-items.ts")>();
  return {
    ...actual,
    projectPathMenuItems: (opts: {
      absolutePath: string;
    }) => [
      {
        label: "Open in",
        testId: "open-in-menu",
        onSelect: () => {
          void opts.absolutePath;
        },
      },
      {
        label: "Copy path",
        testId: "path-menu-copy-path",
        onSelect: () => {
          void opts.absolutePath;
        },
      },
    ],
  };
});

function manyRoots(n: number): ProjectRoot[] {
  return Array.from({ length: n }, (_, i) => ({
    id: `root-${i}`,
    path: `/Users/me/proj-${i}`,
    label: `proj-${i}`,
    is_primary: i === 0,
    added_at: "2025-01-01T00:00:00Z",
    kind: "attached" as const,
  }));
}

describe("ProjectFolderZone", () => {
  it("opens Reveal + Copy path context menu on folder root rows", () => {
    render(() => (
      <ProjectFolderZone
        roots={roots}
        projectId="proj-1"
        onAddFolder={vi.fn()}
        onDetach={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("project-folder-summary"));
    flush();
    fireEvent.contextMenu(screen.getByTestId("project-folder-row-root-a"));
    flush();
    expect(screen.getByTestId("context-menu")).toBeTruthy();
    expect(screen.getByTestId("open-in-menu")).toBeTruthy();
    expect(screen.getByTestId("path-menu-copy-path")).toBeTruthy();
  });

  it("offers clear remove affordances in the row and its context menu", () => {
    const onDetach = vi.fn();
    render(() => (
      <ProjectFolderZone
        roots={roots}
        projectId="proj-1"
        onAddFolder={vi.fn()}
        onDetach={onDetach}
      />
    ));
    fireEvent.click(screen.getByTestId("project-folder-summary"));
    flush();
    fireEvent.click(screen.getByTestId("project-folder-remove-root-a"));
    expect(onDetach).toHaveBeenCalledWith("root-a");

    fireEvent.contextMenu(screen.getByTestId("project-folder-row-root-a"));
    flush();
    fireEvent.click(screen.getByTestId("project-folder-menu-remove-root-a"));
    expect(onDetach).toHaveBeenCalledTimes(2);
  });

  it("keeps the folder list collapsed until the summary is opened", () => {
    render(() => (
      <ProjectFolderZone
        roots={roots}
        projectId="proj-1"
        onAddFolder={vi.fn()}
        onDetach={vi.fn()}
      />
    ));
    const summary = screen.getByTestId("project-folder-summary");
    expect(summary.getAttribute("aria-expanded")).toBe("false");
    // Rows stay mounted but hidden, so nothing below the cluster reflows.
    expect(screen.getByTestId("project-folder-row-root-a").offsetParent).toBe(
      null,
    );
    fireEvent.click(summary);
    flush();
    expect(summary.getAttribute("aria-expanded")).toBe("true");
  });

  it("caps the pile at three tiles and counts the rest", () => {
    render(() => (
      <ProjectFolderZone
        roots={manyRoots(12)}
        projectId="proj-1"
        onAddFolder={vi.fn()}
        onDetach={vi.fn()}
      />
    ));
    // Multiple roots share one summary row.
    expect(screen.getByTestId("project-folder-overflow").textContent).toBe("+9");
    expect(
      screen.getByTestId("project-folder-summary").textContent,
    ).toContain("proj-0");
  });

  it("leads the pile with the primary root", () => {
    const shuffled: ProjectRoot[] = [
      { ...manyRoots(3)[0]!, id: "sec", label: "second", is_primary: false },
      { ...manyRoots(3)[1]!, id: "main", label: "main", is_primary: true },
    ];
    render(() => (
      <ProjectFolderZone
        roots={shuffled}
        projectId="proj-1"
        onAddFolder={vi.fn()}
        onDetach={vi.fn()}
      />
    ));
    expect(
      screen.getByTestId("project-folder-summary").textContent,
    ).toContain("main");
  });

  it("renders the host label while retaining the physical path as its tooltip", () => {
    render(() => (
      <ProjectFolderZone
        roots={[{ ...roots[0]!, path: "/Users/me/soc-tools", label: "SOC Tools" }]}
        projectId="proj-1"
        onAddFolder={vi.fn()}
        onDetach={vi.fn()}
      />
    ));
    const summary = screen.getByTestId("project-folder-summary");
    expect(summary.textContent).toContain("SOC Tools");
    expect(summary.querySelector(".project-folders__path")?.getAttribute("data-tip"))
      .toBe("/Users/me/soc-tools");
  });

  it("keeps Add reachable without expanding", () => {
    const onAddFolder = vi.fn();
    render(() => (
      <ProjectFolderZone
        roots={manyRoots(6)}
        projectId="proj-1"
        onAddFolder={onAddFolder}
        onDetach={vi.fn()}
      />
    ));
    fireEvent.click(screen.getByTestId("project-folder-add"));
    expect(onAddFolder).toHaveBeenCalledOnce();
  });

  const zone = (props: Partial<Parameters<typeof ProjectFolderZone>[0]>) => {
    const calls = { onRetryPromotion: vi.fn(), onCancelPromotion: vi.fn(), onSaveDraft: vi.fn() };
    render(() => (
      <ProjectFolderZone roots={roots} projectId="proj-1" onAddFolder={vi.fn()} onDetach={vi.fn()} {...calls} {...props} />
    ));
    return calls;
  };
  const promotion = (over: Partial<ProjectPromotion>): ProjectPromotion => ({
    promotion_id: "00000000-0000-0000-0000-000000000001",
    destination_path: "/Users/me/site", init_git: false, phase: "queued", updated_at: "2025-01-01T00:00:00Z", ...over,
  });

  for (const phase of ["queued", "staged", "installed", "committed"] as const) {
    it(`lets a save that stopped while ${phase} go on, and undoes it only before the folder is in use`, () => {
      const isDraft = phase !== "committed";
      const calls = zone({ isDraft, promotion: promotion({ phase, recovery_code: "step_failed" }) });
      expect(screen.queryByTestId("project-folder-save-draft")).toBeNull();
      fireEvent.click(assertNamedControl(screen.getByTestId("retry"), "button"));
      expect(calls.onRetryPromotion).toHaveBeenCalledOnce();
      const cancel = screen.queryByTestId("cancel");
      expect(cancel !== null).toBe(isDraft);
      if (cancel) fireEvent.click(assertNamedControl(cancel, "button"));
      expect(calls.onCancelPromotion).toHaveBeenCalledTimes(isDraft ? 1 : 0);
    });

    it(`lets a save that waits while ${phase} be undone only before the folder is in use`, () => {
      const isDraft = phase !== "committed";
      const calls = zone({ isDraft, promotion: promotion({ phase, waiting_for: "command" }) });
      expect(screen.queryByTestId("retry")).toBeNull();
      const cancel = screen.queryByTestId("cancel");
      expect(cancel !== null).toBe(isDraft);
      if (cancel) fireEvent.click(assertNamedControl(cancel, "button"));
      expect(calls.onCancelPromotion).toHaveBeenCalledTimes(isDraft ? 1 : 0);
    });

    it(`asks for nothing while a save that is ${phase} runs`, () => {
      zone({ isDraft: phase !== "committed", promotion: promotion({ phase }) });
      expect(screen.queryByTestId("retry")).toBeNull();
      expect(screen.queryByTestId("cancel")).toBeNull();
    });
  }

  it("shows a leftover draft folder where this device can and says nothing without one", () => {
    const [path, setPath] = createSignal<string | undefined>("/Users/me/drafts/proj-1");
    const show = vi.fn();
    render(() => (
      <ProjectFolderZone roots={roots} projectId="proj-1" onAddFolder={vi.fn()} onDetach={vi.fn()}
        leftoverDraftPath={path()} onShowLeftover={show} />
    ));
    expect(screen.getByTestId("project-folder-leftover").textContent).toContain("/Users/me/drafts/proj-1");
    fireEvent.click(assertNamedControl(screen.getByTestId("show-leftover"), "button"));
    expect(show).toHaveBeenCalledWith("/Users/me/drafts/proj-1");
    setPath(undefined);
    flush();
    expect(screen.queryByTestId("project-folder-leftover")).toBeNull();
    expect(screen.queryByTestId("show-leftover")).toBeNull();
  });

  it("names the leftover folder of a save by whether the project already works in the chosen folder", () => {
    const [phase, setPhase] = createSignal<ProjectPromotion["phase"]>("staged");
    render(() => (
      <ProjectFolderZone roots={roots} projectId="proj-1" onAddFolder={vi.fn()} onDetach={vi.fn()}
        promotion={promotion({ phase: phase(), recovery_code: "step_failed" })} leftoverDraftPath="/srv/site.stage" />
    ));
    const text = () => screen.getByTestId("project-folder-leftover").textContent;
    const pending = text();
    expect(pending).toContain("/srv/site.stage");
    setPhase("committed");
    flush();
    expect(text()).not.toBe(pending);
  });

  it("names the draft folder once while it could not be removed, and only then", () => {
    const path = "/Users/me/drafts/proj-1";
    const [code, setCode] = createSignal<ProjectPromotion["recovery_code"]>("cleanup_failed");
    render(() => (
      <ProjectFolderZone roots={roots} projectId="proj-1" onAddFolder={vi.fn()} onDetach={vi.fn()}
        promotion={promotion({ phase: "committed", recovery_code: code() })} leftoverDraftPath={path} onShowLeftover={vi.fn()} />
    ));
    expect(screen.getByTestId("project-folder-promote-pending").textContent).toContain(path);
    expect(screen.queryByTestId("project-folder-leftover")).toBeNull();
    expect(screen.getByTestId("show-leftover")).toBeTruthy();
    setCode("step_failed");
    flush();
    expect(screen.getByTestId("project-folder-promote-pending").textContent).not.toContain(path);
    expect(screen.getByTestId("project-folder-leftover").textContent).toContain(path);
  });

  it("names a leftover draft folder without a control where it cannot be shown", () => {
    zone({ leftoverDraftPath: "/srv/drafts/proj-1" });
    expect(screen.getByTestId("project-folder-leftover").textContent).toContain("/srv/drafts/proj-1");
    expect(screen.queryByTestId("show-leftover")).toBeNull();
  });
});
