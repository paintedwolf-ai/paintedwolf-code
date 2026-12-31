import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it, vi } from "vitest";
import { render, screen } from "@solidjs/testing-library";
import type {
  Blueprint,
  BlueprintMeta,
  BlueprintTask,
  BlueprintTasksError,
} from "../../api/types.ts";
import { blueprintCardViewFromMeta } from "../../blueprint/blueprint-card-view.ts";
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
  displayContent?: string | null;
  tasks?: readonly BlueprintTask[] | null;
  tasksError?: BlueprintTasksError | null;
  tasksMissing?: boolean;
  loading?: boolean;
}) {
  const onApprove = vi.fn();
  const res = render(() => (
    <BlueprintCard
      anchorId="bp-tasks-card"
      view={blueprintCardViewFromMeta(cardMeta())}
      blueprintName="Server tasks plan"
      content={opts.content}
      displayContent={opts.displayContent}
      tasks={opts.tasks}
      tasksError={opts.tasksError}
      tasksMissing={opts.tasksMissing}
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
    const roots = [
      {
        id: "root-1",
        label: "repo",
        path: "/repo",
        is_primary: true,
        added_at: "2026-12-30T00:00:00Z",
        kind: "attached" as const,
      },
    ];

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

  it("blocks approval with a clear message when an answer has neither tasks nor tasks_error", () => {
    const { onApprove, unmount } = renderCardWithTasks({
      content: "# Legacy server\n\n## Goal\n\nNo tasks field.\n",
      tasks: null,
      tasksError: null,
      tasksMissing: true,
    });
    expect(screen.getByTestId("blueprint-tasks-missing").textContent).toMatch(
      /tasks are unavailable/i,
    );
    const cardApprove = screen.getByTestId("blueprint-approve") as HTMLButtonElement;
    expect(cardApprove.disabled).toBe(true);
    cardApprove.click();
    expect(onApprove).not.toHaveBeenCalled();
    unmount();

    const roots = [
      {
        id: "root-1",
        label: "repo",
        path: "/repo",
        is_primary: true,
        added_at: "2026-12-30T00:00:00Z",
        kind: "attached" as const,
      },
    ];
    const onModalApprove = vi.fn();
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
        tasksError={null}
        tasksMissing
        awaitingApproval
        canApprove
        changed={false}
        choiceTransitions={[]}
        onClose={vi.fn()}
        onOpenInFiles={vi.fn()}
        onDocumentSessionChange={vi.fn()}
        onApprove={onModalApprove}
        onChoiceTransition={vi.fn()}
        onRequestChanges={vi.fn()}
      />
    ));
    expect(screen.getByTestId("blueprint-tasks-missing").textContent).toMatch(
      /tasks are unavailable/i,
    );
    const modalApprove = screen.getByTestId("blueprint-review-approve") as HTMLButtonElement;
    expect(modalApprove.disabled).toBe(true);
    modalApprove.click();
    expect(onModalApprove).not.toHaveBeenCalled();
  });

  it("shows no red tasks-missing error on an old card without a loaded plan or during a refresh", () => {
    const oldCard = render(() => (
      <BlueprintCard
        anchorId="bp-old-card"
        view={blueprintCardViewFromMeta(
          cardMeta({
            status: "approved",
            phase: "building",
            can_approve: false,
            show_actions: false,
          }),
        )}
        blueprintName="Older plan"
        content="# Older plan\n\n## Goal\n\nAlready approved.\n"
        tasks={null}
        tasksError={null}
        tasksMissing={false}
        loading={false}
        warning={null}
        onRevise={vi.fn()}
        onOpen={vi.fn()}
      />
    ));
    expect(screen.queryByTestId("blueprint-tasks-missing")).toBeNull();
    expect(screen.queryByTestId("blueprint-tasks-error")).toBeNull();
    oldCard.unmount();

    const refreshingCard = renderCardWithTasks({
      content: "# Active plan\n\n## Goal\n\nRefreshing tasks.\n",
      tasks: null,
      tasksError: null,
      tasksMissing: false,
      loading: false,
    });
    expect(screen.queryByTestId("blueprint-tasks-missing")).toBeNull();
    expect(screen.queryByTestId("blueprint-tasks-error")).toBeNull();
    refreshingCard.unmount();
  });

  it("decodes real Go-encoded Blueprint JSON answers and uses host display_content without client block search", () => {
    const raw = readFileSync(
      resolve(__dirname, "__fixtures__/server-encoded-blueprints.json"),
      "utf8",
    );
    const wire = JSON.parse(raw) as {
      explicit: Blueprint;
      default: Blueprint;
      refused: Blueprint;
    };

    // Valid plan: Go omitted tasks_error completely and stripped the read block in display_content.
    expect("tasks_error" in wire.explicit).toBe(false);
    expect(wire.explicit.display_content).toBeDefined();
    expect(wire.explicit.display_content).not.toContain("<!-- lycaon:tasks");
    expect(wire.explicit.display_content).toContain("résumé");

    const explicitCard = renderCardWithTasks({
      content: wire.explicit.content,
      displayContent: wire.explicit.display_content,
      tasks: wire.explicit.tasks,
      tasksError: wire.explicit.tasks_error ?? null,
    });
    expect(screen.getByTestId("blueprint-task-t1").textContent).toContain("Update parser");
    expect(screen.getByTestId("blueprint-task-t2-depends-on").textContent).toContain("t1");
    expect((screen.getByTestId("blueprint-approve") as HTMLButtonElement).disabled).toBe(false);
    explicitCard.unmount();

    // Default plan: Go omitted tasks_error and synthesized one default task.
    expect("tasks_error" in wire.default).toBe(false);
    const defaultCard = renderCardWithTasks({
      content: wire.default.content,
      displayContent: wire.default.display_content,
      tasks: wire.default.tasks,
      tasksError: wire.default.tasks_error ?? null,
    });
    expect(screen.getByTestId("blueprint-tasks-heading").textContent).toContain("1 default");
    expect((screen.getByTestId("blueprint-approve") as HTMLButtonElement).disabled).toBe(false);
    defaultCard.unmount();

    // Refused plan: Go encoded tasks_error and omitted tasks; approval is disabled.
    expect("tasks" in wire.refused).toBe(false);
    expect(wire.refused.tasks_error?.reason).toBe("dependency_cycle");
    const refusedCard = renderCardWithTasks({
      content: wire.refused.content,
      displayContent: wire.refused.display_content,
      tasks: wire.refused.tasks ?? null,
      tasksError: wire.refused.tasks_error ?? null,
    });
    expect(screen.getByTestId("blueprint-tasks-error").textContent).toContain("dependency cycle");
    expect((screen.getByTestId("blueprint-approve") as HTMLButtonElement).disabled).toBe(true);
    refusedCard.unmount();
  });

  it("shows HTML comments, unclosed comments, --!>, hidden elements, script, front matter, second tasks block, <br>, and invisible chars literally in BlueprintCard", () => {
    const body = [
      "---",
      "status: draft",
      "secret_fm: visible-in-code-block",
      "---",
      "# Plan",
      "",
      "Line<br>break and body\u200Bzero\u202Edir.",
      "",
      '<div hidden>hidden div text</div>',
      "",
      "<script>alert(1)</script>",
      "",
      '<!-- lycaon:tasks [{"id":"second","title":"Second block"}] -->',
      "",
      "<!-- bang comment --!>",
      "",
      "<!-- unclosed comment tail",
    ].join("\n");

    const card = renderCardWithTasks({
      content: body,
      displayContent: body,
      tasks: [
        {
          id: "t1",
          title: "Task\u200Btitle\u202Echeck",
          files: ["a\u200B.go"],
          default: false,
        },
      ],
    });

    const renderedBody = screen.getByTestId("blueprint-card-body");
    const text = renderedBody.textContent ?? "";
    expect(text).toContain("secret_fm: visible-in-code-block");
    expect(renderedBody.querySelector("pre code")?.textContent).toContain(
      "secret_fm: visible-in-code-block",
    );
    expect(text).toContain("Line<br>break");
    expect(renderedBody.querySelector("br")).toBeNull();
    expect(text).toContain("body[U+200B]zero[U+202E]dir.");
    expect(text).toContain("<div hidden>hidden div text</div>");
    expect(renderedBody.querySelector("[hidden]")).toBeNull();
    expect(text).toContain("<script>alert(1)</script>");
    expect(renderedBody.querySelector("script")).toBeNull();
    expect(text).toContain('<!-- lycaon:tasks [{"id":"second","title":"Second block"}] -->');
    expect(text).toContain("<!-- bang comment --!>");
    expect(text).toContain("<!-- unclosed comment tail");
    expect(screen.getByTestId("blueprint-task-t1").textContent).toContain(
      "Task[U+200B]title[U+202E]check",
    );
    expect(screen.getByTestId("blueprint-task-t1-files").textContent).toContain(
      "a[U+200B].go",
    );
    card.unmount();
  });

  it("shows link defs, fence info, link targets/titles, raw images, entities, and preserves Persian ZWNJ and emoji in BlueprintCard", () => {
    const body = [
      "[//]: # (HIDDEN_MD_COMMENT)",
      "",
      "```ts HIDDEN_FENCE_META",
      "const x = 1;",
      "```",
      "",
      '[Click](https://ex.test/HIDDEN_URL "HIDDEN_TITLE") [](https://empty.test/EMPTY_URL)',
      "",
      '![HIDDEN_ALT](https://img.test/pic.png "HIDDEN_IMG_TITLE")',
      "",
      "Entity &#8203; and \u200B: NOT_A_DEF",
      "",
      "Persian می‌خواهم and emoji 👨‍👩‍👧‍👦.",
    ].join("\n");

    const card = renderCardWithTasks({
      content: body,
      displayContent: body,
      tasks: [{ id: "plan-1", title: "Worker leg", files: ["**/*"], default: true }],
    });

    const renderedBody = screen.getByTestId("blueprint-card-body");
    const text = renderedBody.textContent ?? "";
    expect(text).toContain("HIDDEN_MD_COMMENT");
    expect(text).toContain("HIDDEN_FENCE_META");
    expect(text).toContain("HIDDEN_URL");
    expect(text).toContain("HIDDEN_TITLE");
    expect(text).toContain("EMPTY_URL");
    expect(text).toContain("HIDDEN_ALT");
    expect(text).toContain("HIDDEN_IMG_TITLE");
    expect(renderedBody.querySelector("img")).toBeNull();
    expect(text).toContain("Entity [U+200B]");
    expect(text).toContain("[U+200B]: NOT_A_DEF");
    expect(text).toContain("Persian می‌خواهم");
    expect(text).toContain("emoji 👨‍👩‍👧‍👦");
    card.unmount();
  });

  it("expands a card whose heading or second frontmatter title differs from the card title", () => {
    const secondTitle = renderCardWithTasks({
      content: "---\ntitle: Server tasks plan\ntitle: Extra hidden title\n---\n",
      displayContent: "---\ntitle: Server tasks plan\ntitle: Extra hidden title\n---\n",
      tasks: [{ id: "plan-1", title: "Worker leg", files: ["**/*"], default: true }],
    });
    expect(screen.getByTestId("blueprint-card-body").textContent).toContain(
      "Extra hidden title",
    );
    secondTitle.unmount();

    const differentHeading = renderCardWithTasks({
      content: "# Different heading text\n",
      displayContent: "# Different heading text\n",
      tasks: [{ id: "plan-1", title: "Worker leg", files: ["**/*"], default: true }],
    });
    expect(screen.getByTestId("blueprint-card-body").textContent).toContain(
      "Different heading text",
    );
    differentHeading.unmount();
  });
});
