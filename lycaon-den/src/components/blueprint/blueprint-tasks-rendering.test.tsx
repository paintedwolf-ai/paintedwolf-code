import { describe, expect, it, vi } from "vitest";
import { render, screen } from "@solidjs/testing-library";
import type { BlueprintMeta, BlueprintTask, BlueprintTasksError } from "../../api/types.ts";
import { blueprintCardViewFromMeta } from "../../blueprint/blueprint-card-view.ts";
import { blueprintPreviewSource } from "../../blueprint/blueprint-workspace-modal.ts";
import { BlueprintCard } from "./BlueprintCard.tsx";
import { BlueprintReviewModal } from "./BlueprintReviewModal.tsx";

const projectFilesViewSpy = vi.fn();

vi.mock("../../files/components/ProjectFilesView.tsx", () => ({
  ProjectFilesView: (props: Record<string, unknown>) => {
    projectFilesViewSpy(props);
    const doc = props.document as { initialMarkdownView?: string } | undefined;
    return (
      <div
        data-testid="mock-project-files-view"
        data-initial-view={doc?.initialMarkdownView ?? ""}
      />
    );
  },
}));

function cardMeta(overrides: Partial<BlueprintMeta> = {}): BlueprintMeta {
  return {
    blueprint_path: ".paintedwolf/blueprints/plan.md",
    revision: 1,
    revision_key: "rev-1",
    status: "awaiting_approval",
    phase: "ready",
    phase_label: "Ready for review",
    blueprint_title: "Server tasks plan",
    can_approve: true,
    collapsed: false,
    show_actions: true,
    ...overrides,
  };
}

function renderCardWithTasks(opts: {
  content: string;
  tasks?: readonly BlueprintTask[] | null;
  tasksError?: BlueprintTasksError | null;
  loading?: boolean;
}) {
  const onApprove = vi.fn();
  const res = render(() => (
    <BlueprintCard
      anchorId="bp-tasks-card"
      view={blueprintCardViewFromMeta(cardMeta())}
      blueprintName="Server tasks plan"
      content={opts.content}
      tasks={opts.tasks}
      tasksError={opts.tasksError}
      loading={opts.loading ?? false}
      warning={null}
      onRevise={vi.fn()}
      onOpen={vi.fn()}
      onApprove={onApprove}
    />
  ));
  return { ...res, onApprove };
}

describe("P3402 server-driven blueprint task rendering", () => {
  it("renders other-case field names and double-key server results as DOM elements", () => {
    const content =
      '# Plan\n\n## Goal\n\nShip it.\n\n<!-- lycaon:tasks [{"ID":"t1","Title":"Mixed case","Files":["pkg/a.go"],"Verify":["go test ./pkg/..."]},{"id":"t2","title":"Double key","files":["a.go"],"Files":["b.go"]}] -->\n';
    renderCardWithTasks({
      content,
      tasks: [
        {
          id: "t1",
          title: "Mixed case",
          files: ["pkg/a.go"],
          verify: ["go test ./pkg/..."],
          default: false,
        },
        {
          id: "t2",
          title: "Double key",
          files: ["b.go"],
          default: false,
        },
      ],
    });
    expect(screen.getByTestId("blueprint-task-t1-files").textContent).toContain("pkg/a.go");
    expect(screen.getByTestId("blueprint-task-t1-verify").textContent).toContain("go test ./pkg/...");
    expect(screen.getByTestId("blueprint-task-t2-files").textContent).toContain("b.go");
    expect(screen.getByTestId("blueprint-task-t2-files").textContent).not.toContain("a.go");
    // Markdown preview strips the raw tasks block.
    expect(blueprintPreviewSource(content)).not.toContain("<!-- lycaon:tasks");
  });

  it("shows the default task for all four empty forms as one task that may change all files", () => {
    const forms = [
      "# Plan\n\n## Goal\n\nNo block.\n",
      "# Plan\n\n<!-- lycaon:tasks -->\n",
      "# Plan\n\n<!-- lycaon:tasks [] -->\n",
      "# Plan\n\n<!-- lycaon:tasks null -->\n",
    ];
    for (const content of forms) {
      const { unmount } = renderCardWithTasks({
        content,
        tasks: [
          {
            id: "plan-1",
            title: "Worker leg",
            files: ["**/*"],
            default: true,
          },
        ],
      });
      expect(screen.getByTestId("blueprint-tasks-heading").textContent).toContain("1 default");
      expect(screen.getByTestId("blueprint-task-plan-1-scope").textContent).toMatch(/may change all files/i);
      unmount();
    }
  });

  it("shows no file limit when an explicit task has an empty files list", () => {
    renderCardWithTasks({
      content: '# Plan\n\n<!-- lycaon:tasks [{"id":"t1","title":"Any file","files":[]}] -->\n',
      tasks: [{ id: "t1", title: "Any file", files: [], default: false }],
    });
    expect(screen.getByTestId("blueprint-task-t1-files").textContent).toMatch(/no file limit/i);
  });

  it("renders line breaks and <!-- literally in DOM (not through Markdown)", () => {
    renderCardWithTasks({
      content: "# Special\n\n## Goal\n\nBody.\n",
      tasks: [
        {
          id: "t1",
          title: "Line1\n<!-- keep title",
          files: ["dir/<!--file.go"],
          verify: ['echo "<!-- ok"\nprintf done'],
          default: false,
        },
      ],
    });
    const item = screen.getByTestId("blueprint-task-t1");
    expect(item.textContent).toContain("Line1\n<!-- keep title");
    expect(screen.getByTestId("blueprint-task-t1-files").textContent).toContain("dir/<!--file.go");
    expect(screen.getByTestId("blueprint-task-t1-verify").textContent).toContain('echo "<!-- ok"\nprintf done');
  });

  it("shows tasks for a title-only plan with a tasks block, two blocks, and block in code fence", () => {
    const titleOnlyWithBlock =
      '# Title Only\n\n<!-- lycaon:tasks [{"id":"only-1","title":"Only task","files":["x.go"]}] -->\n';
    const { unmount } = renderCardWithTasks({
      content: titleOnlyWithBlock,
      tasks: [{ id: "only-1", title: "Only task", files: ["x.go"], default: false }],
    });
    expect(screen.getByTestId("blueprint-card-body")).toBeTruthy();
    expect(screen.getByTestId("blueprint-task-only-1").textContent).toContain("Only task");
    unmount();

    const fenced =
      '# Fenced\n\n```markdown\n<!-- lycaon:tasks [{"id":"fenced-1","title":"Inside fence","files":["pkg/f.go"]}] -->\n```\n';
    renderCardWithTasks({
      content: fenced,
      tasks: [{ id: "fenced-1", title: "Inside fence", files: ["pkg/f.go"], default: false }],
    });
    expect(screen.getByTestId("blueprint-task-fenced-1").textContent).toContain("Inside fence");
  });

  it("shows refusal reason and blocks approval when server refuses the task graph", () => {
    const { onApprove } = renderCardWithTasks({
      content: "# Cycle\n\n## Goal\n\nBad graph.\n",
      tasks: null,
      tasksError: {
        reason: "dependency_cycle",
        task: "a",
        message: 'Task dependency cycle involving "a".',
      },
    });
    expect(screen.getByTestId("blueprint-tasks-error").textContent).toContain("dependency cycle");
    const approve = screen.getByTestId("blueprint-approve") as HTMLButtonElement;
    expect(approve.disabled).toBe(true);
    approve.click();
    expect(onApprove).not.toHaveBeenCalled();
  });

  it("shows server tasks in BlueprintReviewModal in both preview and code views and blocks approval when refused or stale", () => {
    const roots = [{ id: "root-1", name: "repo", path: "/repo", is_primary: true }] as Parameters<
      typeof BlueprintReviewModal
    >[0]["roots"];

    const { unmount } = render(() => (
      <BlueprintReviewModal
        reviewOpen
        initialView="code"
        selectedBlueprintPath=".paintedwolf/blueprints/plan.md"
        blueprintName="Plan"
        projectId="proj-1"
        appStore={{} as Parameters<typeof BlueprintReviewModal>[0]["appStore"]}
        roots={roots}
        error={null}
        warning={null}
        tasks={[{ id: "t1", title: "Code view task", files: ["a.go"], default: false }]}
        tasksError={null}
        awaitingApproval
        canApprove
        changed={false}
        choiceTransitions={[]}
        onClose={vi.fn()}
        onOpenInFiles={vi.fn()}
        onDocumentSessionChange={vi.fn()}
        onApprove={vi.fn()}
        onChoiceTransition={vi.fn()}
        onRequestChanges={vi.fn()}
      />
    ));
    expect(screen.getByTestId("mock-project-files-view").getAttribute("data-initial-view")).toBe("code");
    expect(screen.getByTestId("blueprint-task-t1").textContent).toContain("Code view task");
    expect((screen.getByTestId("blueprint-review-approve") as HTMLButtonElement).disabled).toBe(false);
    unmount();

    render(() => (
      <BlueprintReviewModal
        reviewOpen
        initialView="preview"
        selectedBlueprintPath=".paintedwolf/blueprints/plan.md"
        blueprintName="Plan"
        projectId="proj-1"
        appStore={{} as Parameters<typeof BlueprintReviewModal>[0]["appStore"]}
        roots={roots}
        error={null}
        warning={null}
        tasks={null}
        tasksError={{
          reason: "write_paths_overlap",
          task: "a",
          other_task: "b",
          message: 'Unordered tasks "a" and "b" have overlapping write paths.',
        }}
        awaitingApproval
        canApprove
        changed={false}
        choiceTransitions={[]}
        onClose={vi.fn()}
        onOpenInFiles={vi.fn()}
        onDocumentSessionChange={vi.fn()}
        onApprove={vi.fn()}
        onChoiceTransition={vi.fn()}
        onRequestChanges={vi.fn()}
      />
    ));
    expect(screen.getByTestId("blueprint-tasks-error").textContent).toContain("overlapping write paths");
    expect((screen.getByTestId("blueprint-review-approve") as HTMLButtonElement).disabled).toBe(true);
  });
});
