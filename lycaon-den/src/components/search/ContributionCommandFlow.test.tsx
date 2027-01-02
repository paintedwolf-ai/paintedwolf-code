import { flush } from "solid-js";
import { assertNamedControl } from "../../test/controls.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import type {
  ContributionChoiceResponse,
  ContributionCommand,
  ContributionFrameResponse,
  ContributionInteractionStep,
} from "../../api/types.ts";
import {
  resetContributionStoreForTest,
  seedContributionFrameForTest,
} from "../../contributions/contribution-store.ts";
import { ContributionCommandFlow } from "./ContributionCommandFlow.tsx";
import { registerCommandContextProvider } from "../../contributions/dispatch.ts";

const clipboard = vi.hoisted(() => ({ copy: vi.fn(async (_text: string) => undefined) }));
vi.mock("../../utils/clipboard.ts", () => ({ copyToClipboard: clipboard.copy }));

function frame(command: ContributionCommand, revision = "frame-1"): ContributionFrameResponse {
  return {
    frame_revision: revision,
    commands: [command],
    menus: [],
    keybindings: [],
    binding_defaults: [],
    editor_actions: [],
    themes: [],
    configuration: [],
    requirements: [],
    search_sources: [],
    operations: [],
    notes: [],
  };
}

function inputCommand(): ContributionCommand {
  return {
    id: "acme/issues:create",
    provider: "acme/issues",
    title: "Create issue",
    category: "Issues",
    icon: "tool",
    executor: "host",
    invocation: "project",
    action_kind: "mcp_tool",
    result_treatment: "output",
    input: [
      { id: "title", title: "Title", type: "string", required: true },
      { id: "priority", title: "Priority", type: "enum", values: ["low", "high"], default: "low" },
    ],
  };
}

afterEach(() => {
  clipboard.copy.mockClear();
  cleanup();
  resetContributionStoreForTest();
});

describe("ContributionCommandFlow", () => {
  it("retains the chosen editor target while a form is filled", async () => {
    const command = inputCommand();
    seedContributionFrameForTest(frame(command));
    let target = { root_id: "root", path: "chosen.ts", document_revision: 4 };
    const release = registerCommandContextProvider(() => target);
    const invokeProjectCommand = vi.fn(async () => ({ status: "completed" as const, frame_revision: "frame-1" }));
    try {
      render(() => <ContributionCommandFlow command={command}
        deps={{ client: stubClient({ invokeProjectCommand }), projectId: "p1", sessionId: null }}
        onBack={vi.fn()} onClose={vi.fn()} />);
      target = { ...target, path: "other.ts", document_revision: 5 };
      fireEvent.input(screen.getByLabelText("Title *"), { target: { value: "Review" } });
      flush();
      fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-run"), "button"));
      flush();
      await waitFor(() => expect(invokeProjectCommand).toHaveBeenCalledOnce());
      expect(invokeProjectCommand).toHaveBeenCalledWith("p1", command.id,
        expect.objectContaining({ context: { root_id: "root", path: "chosen.ts", document_revision: 4 } }));
    } finally { release(); }
  });
  it.each([
    ["string", "textbox"], ["project_path", "textbox"], ["number", "spinbutton"],
    ["boolean", "checkbox"], ["confirmation", "checkbox"], ["choice", "radiogroup"],
  ] as const)("names the %s interaction control from its step title", (kind, role) => {
    const command = inputCommand();
    command.input = [];
    const step: ContributionInteractionStep = {
      id: "answer", title: "Orchard detail", kind, required: true,
      ...(kind === "choice" ? { values: [{ id: "one", label: "One" }] } : {}),
    };
    command.interaction = { steps: [step] };
    seedContributionFrameForTest(frame(command));
    render(() => <ContributionCommandFlow
      command={command}
      deps={{ client: stubClient({}), projectId: "p1", sessionId: null }}
      onBack={vi.fn()} onClose={vi.fn()}
    />);
    expect(screen.getByRole(role, { name: step.title })).toBeTruthy();
  });

  it("collects ordered fields once and presents untrusted output as text", async () => {
    const command = inputCommand();
    seedContributionFrameForTest(frame(command));
    const invokeProjectCommand = vi.fn(async () => ({
      status: "completed" as const,
      frame_revision: "frame-1",
      output: `<img src=x onerror="alert(1)">`,
    }));
    const onBack = vi.fn();
    render(() => (
      <ContributionCommandFlow
        command={command}
        deps={{ client: stubClient({ invokeProjectCommand }), projectId: "p1", sessionId: null }}
        onBack={onBack}
        onClose={vi.fn()}
      />
    ));

    const title = screen.getByLabelText("Title *") as HTMLInputElement;
    await waitFor(() => expect(document.activeElement).toBe(title));
    fireEvent.input(title, { target: { value: "Ship it" } });
    flush();
    fireEvent.click(screen.getByLabelText("Priority"));
    flush();
    fireEvent.click(screen.getByRole("option", { name: "high" }));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-run"), "button"));
    flush();

    await waitFor(() => expect(invokeProjectCommand).toHaveBeenCalledOnce());
    expect(invokeProjectCommand).toHaveBeenCalledWith(
      "p1",
      command.id,
      expect.objectContaining({ args: { title: "Ship it", priority: "high" } }),
    );
    const output = await screen.findByTestId("contribution-command-output");
    expect(output.textContent).toContain("<img src=x");
    expect(output.querySelector("img")).toBeNull();
    fireEvent.click(assertNamedControl(screen.getByTestId("copy"), "button"));
    flush();
    expect(clipboard.copy).toHaveBeenCalledWith(`<img src=x onerror="alert(1)">`);
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-result-back"), "button"));
    flush();
    expect(onBack).toHaveBeenCalledOnce();
    expect(invokeProjectCommand).toHaveBeenCalledOnce();
  });

  it("backs out before submit without creating an invocation", () => {
    const command = inputCommand();
    seedContributionFrameForTest(frame(command));
    const invokeProjectCommand = vi.fn();
    const onBack = vi.fn();
    render(() => (
      <ContributionCommandFlow
        command={command}
        deps={{ client: stubClient({ invokeProjectCommand }), projectId: "p1", sessionId: null }}
        onBack={onBack}
        onClose={vi.fn()}
      />
    ));
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-back"), "button"));
    expect(onBack).toHaveBeenCalledOnce();
    expect(invokeProjectCommand).not.toHaveBeenCalled();
  });

  it.each([
    { selected: ["a", "b"], needsReason: true },
    { selected: ["b", "a"], needsReason: false },
    { selected: ["a"], needsReason: false },
  ])("collects conditional answers for an exact ordered selection of $selected", async ({ selected, needsReason }) => {
    const command: ContributionCommand = {
      ...inputCommand(),
      invocation: "session",
      input: [],
      result_treatment: "discard",
      interaction: {
        steps: [
          {
            id: "teams", title: "Teams", kind: "choice", multiple: true, required: true,
            values: [{ id: "a", label: "Alpha" }, { id: "b", label: "Beta" }],
          },
          { id: "reason", title: "Reason", kind: "string", required: true, if: { step: "teams", is: ["a", "b"] } },
        ],
      },
    };
    seedContributionFrameForTest(frame(command));
    const invokeSessionCommand = vi.fn(async () => ({ status: "completed" as const, frame_revision: "frame-1" }));
    render(() => <ContributionCommandFlow
      command={command}
      deps={{ client: stubClient({ invokeSessionCommand }), projectId: "p1", sessionId: "s1" }}
      onBack={vi.fn()} onClose={vi.fn()}
    />);
    const advance = () => {
      fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
      flush();
    };
    for (const id of selected) {
      fireEvent.click(screen.getByRole("checkbox", { name: id === "a" ? "Alpha" : "Beta" }));
      flush();
    }
    advance();
    if (needsReason) {
      expect(invokeSessionCommand).not.toHaveBeenCalled();
      const reason = screen.getByRole("textbox");
      advance();
      expect(invokeSessionCommand).not.toHaveBeenCalled();
      fireEvent.input(reason, { target: { value: "Joint review" } });
      flush();
      advance();
    }
    await waitFor(() => expect(invokeSessionCommand).toHaveBeenCalledOnce());
    expect(invokeSessionCommand).toHaveBeenCalledWith("s1", command.id, expect.objectContaining({
      args: needsReason ? { teams: selected, reason: "Joint review" } : { teams: selected },
    }));
  });

  it("loads a dynamic picker explicitly, preserves it on Back, and requires confirmation", async () => {
    const command: ContributionCommand = {
      ...inputCommand(),
      input: [],
      result_treatment: "discard",
      interaction: {
        steps: [
          {
            id: "repository",
            title: "Repository",
            kind: "choice",
            required: true,
            source: { requirement: "acme/issues:tracker", tool: "list", inputs: {} },
          },
          { id: "confirm", title: "Create it?", kind: "confirmation", required: true },
        ],
      },
    };
    seedContributionFrameForTest(frame(command));
    const resolveContributionChoices = vi.fn(async () => ({
      frame_revision: "frame-1",
      provider: "tracker",
      choices: [{ id: "repo-1", label: "Repository one" }],
    }));
    const invokeProjectCommand = vi.fn(async () => ({ status: "completed" as const, frame_revision: "frame-1" }));
    render(() => (
      <ContributionCommandFlow
        command={command}
        deps={{ client: stubClient({ resolveContributionChoices, invokeProjectCommand }), projectId: "p1", sessionId: null }}
        onBack={vi.fn()}
        onClose={vi.fn()}
      />
    ));

    expect(resolveContributionChoices).not.toHaveBeenCalled();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-load-choices"), "button"));
    flush();
    const choice = await screen.findByLabelText("Repository one");
    fireEvent.click(choice);
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-back"), "button"));
    flush();
    expect((screen.getByLabelText("Repository one") as HTMLInputElement).checked).toBe(true);
    expect(resolveContributionChoices).toHaveBeenCalledOnce();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();
    await screen.findByRole("alert");
    fireEvent.click(screen.getByRole("checkbox"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();
    await waitFor(() => expect(invokeProjectCommand).toHaveBeenCalledOnce());
    expect(invokeProjectCommand).toHaveBeenCalledWith(
      "p1",
      command.id,
      expect.objectContaining({ args: { repository: "repo-1", confirm: true } }),
    );
    expect(resolveContributionChoices).toHaveBeenCalledOnce();
  });

  it("asks for choices with the answers before the question only", async () => {
    const command: ContributionCommand = {
      ...inputCommand(),
      input: [],
      interaction: {
        steps: [
          { id: "organization", title: "Organization", kind: "string", required: true },
          {
            id: "repository", title: "Repository", kind: "choice", required: true,
            source: { requirement: "acme/issues:tracker", tool: "list", inputs: { organization: "organization" } },
          },
          { id: "note", title: "Note", kind: "string", required: false },
        ],
      },
    };
    seedContributionFrameForTest(frame(command));
    const resolveContributionChoices = vi.fn(async () => ({
      frame_revision: "frame-1", provider: "tracker", choices: [{ id: "repo-1", label: "Repository one" }],
    }));
    const invokeProjectCommand = vi.fn(async () => ({ status: "completed" as const, frame_revision: "frame-1" }));
    render(() => (
      <ContributionCommandFlow
        command={command}
        initialAnswers={{ organization: "acme", note: "kept" }}
        deps={{ client: stubClient({ resolveContributionChoices, invokeProjectCommand }), projectId: "p1", sessionId: null }}
        onBack={vi.fn()}
        onClose={vi.fn()}
      />
    ));
    const advance = () => {
      fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
      flush();
    };
    advance();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-load-choices"), "button"));
    fireEvent.click(await screen.findByLabelText("Repository one"));
    flush();
    expect(resolveContributionChoices).toHaveBeenCalledWith(
      "p1", command.id, "repository",
      { frame_revision: "frame-1", answers: { organization: "acme" } },
      expect.any(AbortSignal),
    );

    advance();
    advance();
    await waitFor(() => expect(invokeProjectCommand).toHaveBeenCalledWith("p1", command.id,
      expect.objectContaining({ args: { organization: "acme", repository: "repo-1", note: "kept" } })));
  });

  it("does not run again while an answer is edited during a run", async () => {
    const command: ContributionCommand = {
      ...inputCommand(),
      input: [],
      interaction: {
        steps: [
          {
            id: "scope", title: "Scope", kind: "choice", required: true,
            values: [{ id: "all", label: "All" }, { id: "none", label: "None" }, { id: "one", label: "One" }],
          },
          {
            id: "repository", title: "Repository", kind: "choice", required: true, if: { step: "scope", is: "one" },
            source: { requirement: "acme/issues:tracker", tool: "list", inputs: {} },
          },
        ],
      },
    };
    seedContributionFrameForTest(frame(command));
    let finish!: () => void;
    const invokeProjectCommand = vi.fn(() => new Promise<{ status: "completed"; frame_revision: string; output: string }>((resolve) => {
      finish = () => resolve({ status: "completed", frame_revision: "frame-1", output: "done" });
    }));
    render(() => (
      <ContributionCommandFlow
        command={command}
        deps={{ client: stubClient({ invokeProjectCommand }), projectId: "p1", sessionId: null }}
        onBack={vi.fn()}
        onClose={vi.fn()}
      />
    ));
    fireEvent.click(screen.getByLabelText("All"));
    flush();
    const run = assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button") as HTMLButtonElement;
    fireEvent.click(run);
    flush();
    expect(invokeProjectCommand).toHaveBeenCalledOnce();

    fireEvent.click(screen.getByLabelText("None"));
    flush();
    expect(run.disabled).toBe(true);
    fireEvent.click(run);
    flush();
    expect(invokeProjectCommand).toHaveBeenCalledOnce();

    finish();
    expect((await screen.findByTestId("contribution-command-output")).textContent).toBe("done");
  });

  it("cancels dependency-stale choice requests and ignores their responses", async () => {
    const command: ContributionCommand = {
      ...inputCommand(),
      input: [],
      result_treatment: "discard",
      interaction: {
        steps: [
          {
            id: "organization",
            title: "Organization",
            kind: "choice",
            required: true,
            values: [{ id: "a", label: "Organization A" }, { id: "b", label: "Organization B" }],
          },
          {
            id: "repository",
            title: "Repository",
            kind: "choice",
            required: true,
            source: { requirement: "acme/issues:tracker", tool: "list", inputs: { organization: "organization" } },
          },
        ],
      },
    };
    seedContributionFrameForTest(frame(command));
    let resolveFirst!: (value: ContributionChoiceResponse) => void;
    let resolveSecond!: (value: ContributionChoiceResponse) => void;
    const first = new Promise<ContributionChoiceResponse>((resolve) => { resolveFirst = resolve; });
    const second = new Promise<ContributionChoiceResponse>((resolve) => { resolveSecond = resolve; });
    const resolveContributionChoices = vi.fn()
      .mockReturnValueOnce(first)
      .mockReturnValueOnce(second);
    render(() => (
      <ContributionCommandFlow
        command={command}
        deps={{ client: stubClient({ resolveContributionChoices }), projectId: "p1", sessionId: null }}
        onBack={vi.fn()}
        onClose={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByLabelText("Organization A"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-load-choices"), "button"));
    flush();
    const firstSignal = resolveContributionChoices.mock.calls[0]?.[4] as AbortSignal;
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-back"), "button"));
    flush();
    fireEvent.click(screen.getByLabelText("Organization B"));
    flush();
    expect(firstSignal.aborted).toBe(true);
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-load-choices"), "button"));
    flush();

    resolveFirst({ frame_revision: "frame-1", provider: "tracker", choices: [{ id: "old", label: "Old repository" }] });
    await Promise.resolve();
    expect(screen.queryByLabelText("Old repository")).toBeNull();
    resolveSecond({ frame_revision: "frame-1", provider: "tracker", choices: [{ id: "new", label: "New repository" }] });
    expect(await screen.findByLabelText("New repository")).toBeTruthy();
  });

  it("clears dependent answers and transitive choices when an earlier answer changes while keeping independent answers", async () => {
    const command: ContributionCommand = {
      ...inputCommand(),
      input: [],
      result_treatment: "discard",
      interaction: {
        steps: [
          {
            id: "notes",
            title: "Notes",
            kind: "string",
            required: false,
          },
          {
            id: "organization",
            title: "Organization",
            kind: "choice",
            required: true,
            values: [{ id: "a", label: "Organization A" }, { id: "b", label: "Organization B" }],
          },
          {
            id: "repository",
            title: "Repository",
            kind: "choice",
            required: true,
            source: { requirement: "acme/issues:tracker", tool: "list_repos", inputs: { organization: "organization" } },
          },
          {
            id: "branch",
            title: "Branch",
            kind: "choice",
            required: true,
            source: { requirement: "acme/issues:tracker", tool: "list_branches", inputs: { repository: "repository" } },
          },
        ],
      },
    };
    seedContributionFrameForTest(frame(command));
    const resolveContributionChoices = vi.fn(async (_projectId: string, _commandId: string, stepId: string, req: { answers?: Record<string, unknown> }) => {
      if (stepId === "repository") {
        return req.answers?.organization === "a"
          ? { frame_revision: "frame-1", provider: "tracker", choices: [{ id: "repo-a", label: "Repo A" }] }
          : { frame_revision: "frame-1", provider: "tracker", choices: [{ id: "repo-b", label: "Repo B" }] };
      }
      return req.answers?.repository === "repo-a"
        ? { frame_revision: "frame-1", provider: "tracker", choices: [{ id: "branch-a", label: "Branch A" }] }
        : { frame_revision: "frame-1", provider: "tracker", choices: [{ id: "branch-b", label: "Branch B" }] };
    });
    const invokeProjectCommand = vi.fn(async () => ({ status: "completed" as const, frame_revision: "frame-1" }));
    render(() => (
      <ContributionCommandFlow
        command={command}
        deps={{ client: stubClient({ resolveContributionChoices, invokeProjectCommand }), projectId: "p1", sessionId: null }}
        onBack={vi.fn()}
        onClose={vi.fn()}
      />
    ));

    // Step 1: independent answer.
    fireEvent.input(screen.getByRole("textbox", { name: "Notes" }), { target: { value: "keep-notes" } });
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();

    // Step 2: pick Organization A.
    fireEvent.click(screen.getByLabelText("Organization A"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();

    // Step 3: load and pick Repo A.
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-load-choices"), "button"));
    flush();
    fireEvent.click(await screen.findByLabelText("Repo A"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();

    // Step 4: load and pick Branch A.
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-load-choices"), "button"));
    flush();
    fireEvent.click(await screen.findByLabelText("Branch A"));
    flush();

    // Back to Organization without changing it: Repo A and Branch A stay intact.
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-back"), "button"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-back"), "button"));
    flush();
    fireEvent.click(screen.getByLabelText("Organization A"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();
    expect((screen.getByLabelText("Repo A") as HTMLInputElement).checked).toBe(true);

    // Back to Organization and switch to B: dependent choices and answers clear.
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-back"), "button"));
    flush();
    fireEvent.click(screen.getByLabelText("Organization B"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();

    // Repository step shows Load choices and cannot advance with the stale answer from A.
    expect(screen.getByTestId("contribution-command-load-choices")).toBeTruthy();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(invokeProjectCommand).not.toHaveBeenCalled();

    // Load fresh repository choices for B and pick Repo B.
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-load-choices"), "button"));
    flush();
    fireEvent.click(await screen.findByLabelText("Repo B"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();

    // Transitive Branch step also cleared and requires a fresh selection before Run.
    expect(screen.getByTestId("contribution-command-load-choices")).toBeTruthy();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(invokeProjectCommand).not.toHaveBeenCalled();

    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-load-choices"), "button"));
    flush();
    fireEvent.click(await screen.findByLabelText("Branch B"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-step-primary"), "button"));
    flush();

    await waitFor(() => expect(invokeProjectCommand).toHaveBeenCalledOnce());
    expect(invokeProjectCommand).toHaveBeenCalledWith(
      "p1",
      command.id,
      expect.objectContaining({
        args: {
          notes: "keep-notes",
          organization: "b",
          repository: "repo-b",
          branch: "branch-b",
        },
      }),
    );
  });

  it("rejects submitting or loading choices when the contribution frame changes while the form is open", async () => {
    const originalCommand = inputCommand();
    const replacedCommand: ContributionCommand = {
      ...originalCommand,
      title: "Delete issue",
    };
    seedContributionFrameForTest(frame(originalCommand, "frame-1"));
    const invokeProjectCommand = vi.fn(async () => ({ status: "completed" as const, frame_revision: "frame-2" }));
    const onClose = vi.fn();
    render(() => (
      <ContributionCommandFlow
        command={originalCommand}
        deps={{ client: stubClient({ invokeProjectCommand }), projectId: "p1", sessionId: null }}
        onBack={vi.fn()}
        onClose={onClose}
      />
    ));

    fireEvent.input(screen.getByLabelText("Title *"), { target: { value: "Review" } });
    flush();
    seedContributionFrameForTest(frame(replacedCommand, "frame-2"));
    flush();

    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-run"), "button"));
    flush();
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(invokeProjectCommand).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();

    cleanup();

    // Dynamic choice loading also refuses a superseded frame.
    const choiceCommand: ContributionCommand = {
      ...originalCommand,
      input: [],
      interaction: {
        steps: [
          {
            id: "repository",
            title: "Repository",
            kind: "choice",
            required: true,
            source: { requirement: "acme/issues:tracker", tool: "list_repos" },
          },
        ],
      },
    };
    seedContributionFrameForTest(frame(choiceCommand, "frame-1"));
    const resolveContributionChoices = vi.fn(async () => ({
      frame_revision: "frame-2",
      provider: "tracker",
      choices: [{ id: "repo-1", label: "Repo 1" }],
    }));
    render(() => (
      <ContributionCommandFlow
        command={choiceCommand}
        deps={{ client: stubClient({ resolveContributionChoices }), projectId: "p1", sessionId: null }}
        onBack={vi.fn()}
        onClose={vi.fn()}
      />
    ));
    seedContributionFrameForTest(frame({ ...choiceCommand, title: "Replaced choice command" }, "frame-2"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-load-choices"), "button"));
    flush();
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(resolveContributionChoices).not.toHaveBeenCalled();
  });
});

describe("input field values", () => {
  it("string_list keeps the newline the user just typed", async () => {
    const command: ContributionCommand = {
      ...inputCommand(),
      input: [{ id: "labels", title: "Labels", type: "string_list", required: false }],
    };
    seedContributionFrameForTest(frame(command));
    render(() => (
      <ContributionCommandFlow
        command={command}
        deps={{ client: null, projectId: "p1", sessionId: null }}
        onBack={vi.fn()}
        onClose={vi.fn()}
      />
    ));
    const area = document.querySelector("textarea") as HTMLTextAreaElement;
    expect(area).toBeTruthy();
    // Type an entry, press Enter (newline lands in the raw text), keep typing.
    fireEvent.input(area, { target: { value: "first\n" } });
    expect(area.value).toBe("first\n");
    fireEvent.input(area, { target: { value: "first\nsecond" } });
    expect(area.value).toBe("first\nsecond");
  });

  it("an interaction step kind this version does not know offers no widget", () => {
    const command = inputCommand();
    command.input = [];
    command.interaction = { steps: [{ id: "answer", title: "Orchard detail", kind: "future_kind", required: true } as unknown as ContributionInteractionStep] };
    seedContributionFrameForTest(frame(command));
    render(() => <ContributionCommandFlow
      command={command}
      deps={{ client: stubClient({}), projectId: "p1", sessionId: null }}
      onBack={vi.fn()} onClose={vi.fn()}
    />);
    expect(screen.getByTestId("contribution-command-field-unsupported")).toBeTruthy();
  });

  it("an input type this version does not know offers no widget", () => {
    const command = {
      ...inputCommand(),
      input: [{ id: "shape", title: "Shape", type: "future_type", required: false }],
    } as unknown as ContributionCommand;
    seedContributionFrameForTest(frame(command));
    render(() => (
      <ContributionCommandFlow
        command={command}
        deps={{ client: null, projectId: "p1", sessionId: null }}
        onBack={vi.fn()}
        onClose={vi.fn()}
      />
    ));
    expect(screen.getByTestId("contribution-command-field-unsupported")).toBeTruthy();
    expect(document.querySelector("input, textarea")).toBeNull();
  });

  it("a cleared number field is empty, not NaN", async () => {
    const command: ContributionCommand = {
      ...inputCommand(),
      input: [{ id: "count", title: "Count", type: "number", required: true }],
    };
    seedContributionFrameForTest(frame(command));
    const invokeProjectCommand = vi.fn(async () => ({
      status: "completed" as const,
      frame_revision: "frame-1",
    }));
    render(() => (
      <ContributionCommandFlow
        command={command}
        deps={{ client: stubClient({ invokeProjectCommand }), projectId: "p1", sessionId: null }}
        onBack={vi.fn()}
        onClose={vi.fn()}
      />
    ));
    const field = document.querySelector('input[type="number"]') as HTMLInputElement;
    expect(field).toBeTruthy();
    fireEvent.input(field, { target: { value: "" } });
    fireEvent.click(assertNamedControl(screen.getByTestId("contribution-command-run"), "button"));
    await screen.findByRole("alert");
    expect(invokeProjectCommand).not.toHaveBeenCalled();
  });
});
