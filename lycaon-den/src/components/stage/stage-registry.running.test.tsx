import { Show } from "solid-js";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import { STAGE_REGISTRY, type StageRenderContext } from "./stage-registry.tsx";

vi.mock("../project/ProjectRunningView.tsx", () => ({
  ProjectRunningView: (p: {
    projectId: string;
    back: { label: string; onBack: () => void } | null;
    onOpenSession: (sessionId: string) => void;
  }) => (
    <div>
      <button
        data-testid="running-view"
        data-project={p.projectId}
        data-back={p.back ? p.back.label : "null"}
        onClick={() => p.onOpenSession("session-from-view")}
      />
      <Show when={p.back}>
        {(back) => (
          <button data-testid="running-back" onClick={() => back().onBack()}>
            {back().label}
          </button>
        )}
      </Show>
    </div>
  ),
}));

function context(
  projectId: string | null,
  onOpenSession = vi.fn(),
  back: () => { label: string; onBack: () => void } | null = () => null,
) {
  return {
    projectId,
    projectName: "",
    appStore: {},
    roots: [],
    projects: [],
    back,
    callbacks: { onOpenSession },
  } as unknown as StageRenderContext;
}

describe("running stage", () => {
  it("shows nothing without a project", () => {
    render(() => STAGE_REGISTRY.running.render(context(null)));
    expect(screen.queryByTestId("running-view")).toBeNull();
  });

  it("shows the project's running view, varies project id, and forwards a genuine back destination", () => {
    const onOpenSession = vi.fn();
    const onBack = vi.fn();
    const first = render(() =>
      STAGE_REGISTRY.running.render(
        context("project-1", onOpenSession, () => ({ label: "Back to chat", onBack })),
      ),
    );
    const view = screen.getByTestId("running-view");
    expect(view.getAttribute("data-project")).toBe("project-1");
    expect(view.getAttribute("data-back")).toBe("Back to chat");
    fireEvent.click(screen.getByTestId("running-back"));
    expect(onBack).toHaveBeenCalledTimes(1);
    fireEvent.click(view);
    expect(onOpenSession).toHaveBeenLastCalledWith({ projectId: "project-1", sessionId: "session-from-view" });
    first.unmount();

    render(() =>
      STAGE_REGISTRY.running.render(
        context("project-2", onOpenSession, () => ({ label: "Back to files", onBack })),
      ),
    );
    const secondView = screen.getByTestId("running-view");
    expect(secondView.getAttribute("data-project")).toBe("project-2");
    expect(secondView.getAttribute("data-back")).toBe("Back to files");
    fireEvent.click(secondView);
    expect(onOpenSession).toHaveBeenLastCalledWith({ projectId: "project-2", sessionId: "session-from-view" });
  });
});
