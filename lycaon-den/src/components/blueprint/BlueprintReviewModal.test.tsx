import { createSignal, flush } from "solid-js";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import type { BlueprintTask } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { overlayRel } from "../../platform/files/overlay-dir.ts";
import { BlueprintReviewModal } from "./BlueprintReviewModal.tsx";

const filesViewProps = vi.hoisted(() => vi.fn());
const BLUEPRINT_PATH = overlayRel("blueprints", "2026", "test.md");

vi.mock("../../files/components/ProjectFilesView.tsx", () => ({
  ProjectFilesView: (props: unknown) => {
    filesViewProps(props);
    return <div data-testid="project-files-view" />;
  },
}));

type Overrides = Partial<Parameters<typeof BlueprintReviewModal>[0]>;

const appStore = {
  state: { messages: [], workflowRuns: [], sidecarStatus: "connected" },
  actions: { reportError: vi.fn() },
} as unknown as AppStore;

const roots = [
  {
    id: "root-1",
    path: "/repo",
    label: "repo",
    is_primary: true,
  },
] as Parameters<typeof BlueprintReviewModal>[0]["roots"];

const DEFAULT_TASKS: readonly BlueprintTask[] = [
  { id: "plan-1", title: "Worker leg", files: ["**/*"], default: true },
];

function renderModal(overrides: Overrides = {}) {
  const onClose = vi.fn();
  const onOpenInFiles = vi.fn();
  const onDocumentSessionChange = vi.fn();
  const onApprove = vi.fn();
  const onChoiceTransition = vi.fn();
  const onRequestChanges = vi.fn();
  const result = render(() => (
    <BlueprintReviewModal
      reviewOpen
      initialView="preview"
      selectedBlueprintPath={BLUEPRINT_PATH}
      blueprintName="Test blueprint"
      projectId="project-1"
      appStore={appStore}
      roots={roots}
      error={null}
      warning={null}
      tasks={DEFAULT_TASKS}
      awaitingApproval
      canApprove
      changed={false}
      choiceTransitions={[]}
      onClose={onClose}
      onOpenInFiles={onOpenInFiles}
      onDocumentSessionChange={onDocumentSessionChange}
      onApprove={onApprove}
      onChoiceTransition={onChoiceTransition}
      onRequestChanges={onRequestChanges}
      {...overrides}
    />
  ));
  return {
    result,
    onClose,
    onOpenInFiles,
    onDocumentSessionChange,
    onApprove,
    onChoiceTransition,
    onRequestChanges,
  };
}

describe("BlueprintReviewModal", () => {
  beforeEach(() => {
    document.body.innerHTML = "";
    filesViewProps.mockClear();
  });

  it("hosts the bound blueprint in a single-document Files surface", () => {
    renderModal();
    expect(screen.getByTestId("project-files-view")).toBeTruthy();
    expect(filesViewProps).toHaveBeenCalledOnce();
    expect(filesViewProps.mock.calls[0]?.[0]).toMatchObject({
      projectId: "project-1",
      document: {
        rootId: "root-1",
        path: BLUEPRINT_PATH,
        initialMarkdownView: "preview",
        literalHtml: "all",
      },
    });
    const props = filesViewProps.mock.calls[0]?.[0] as {
      document: { previewSource: (source: string) => string };
    };
    expect(
      props.document.previewSource("---\nstatus: draft\n---\n# Goal"),
    ).toBe("```yaml\n---\nstatus: draft\n---\n```\n\n# Goal");
  });

  it("requires a bound blueprint file", () => {
    renderModal({ selectedBlueprintPath: null });
    expect(screen.queryByTestId("blueprint-review-modal")).toBeNull();
    expect(filesViewProps).not.toHaveBeenCalled();
  });

  it("opens card-initiated editing in the Files code view", () => {
    renderModal({ initialView: "code" });
    expect(filesViewProps.mock.calls[0]?.[0]).toMatchObject({
      document: { initialMarkdownView: "code" },
    });
  });

  it("transfers to Files from the header", () => {
    const { onOpenInFiles } = renderModal();
    screen.getByTestId("blueprint-review-open-files").click();
    expect(onOpenInFiles).toHaveBeenCalledOnce();
  });

  it("approve remains the primary footer action", () => {
    const { onApprove } = renderModal();
    const button = screen.getByTestId(
      "blueprint-review-approve",
    ) as HTMLButtonElement;
    expect(button.disabled).toBe(false);
    button.click();
    expect(onApprove).toHaveBeenCalledOnce();
  });

  it("hides approval chrome when the workflow is not awaiting", () => {
    renderModal({ awaitingApproval: false, canApprove: false });
    expect(screen.queryByTestId("blueprint-review-approve")).toBeNull();
    expect(screen.queryByTestId("blueprint-review-request-changes")).toBeNull();
    expect(screen.getByTestId("blueprint-review-done")).toBeTruthy();
  });

  it("renders host choice arms and fires the matching transition", () => {
    const { onChoiceTransition } = renderModal({
      choiceTransitions: [
        { id: "critique", label: "Run critique", armed: true },
        { id: "deepen", label: "Deepen research", armed: false },
      ],
    });
    screen.getByTestId("blueprint-review-choice-critique").click();
    expect(onChoiceTransition).toHaveBeenCalledWith("critique");
    expect(
      (screen.getByTestId(
        "blueprint-review-choice-deepen",
      ) as HTMLButtonElement).disabled,
    ).toBe(true);
  });

  it("sends request-changes text back to chat", async () => {
    const { onRequestChanges } = renderModal();
    screen.getByTestId("blueprint-review-request-changes").click();
    const input = (await screen.findByTestId(
      "blueprint-review-changes-input",
    )) as HTMLTextAreaElement;
    flush(() => fireEvent.input(input, { target: { value: "Tighten the rollout" } }));
    screen.getByTestId("blueprint-review-changes-send").click();
    await waitFor(() =>
      expect(onRequestChanges).toHaveBeenCalledWith("Tighten the rollout"),
    );
  });

  it("keeps request text when the Files draft cannot be saved", async () => {
    renderModal({ onRequestChanges: vi.fn(async () => false) });
    screen.getByTestId("blueprint-review-request-changes").click();
    const input = (await screen.findByTestId(
      "blueprint-review-changes-input",
    )) as HTMLTextAreaElement;
    flush(() => fireEvent.input(input, { target: { value: "Do not lose this" } }));
    screen.getByTestId("blueprint-review-changes-send").click();
    await waitFor(() => expect(input.value).toBe("Do not lose this"));
    expect(screen.getByTestId("blueprint-review-changes-form")).toBeTruthy();
  });

  it("shows the changed lead when the blueprint moved under approval", () => {
    renderModal({ changed: true });
    expect(screen.getByTestId("blueprint-review-lead-changed")).toBeTruthy();
  });

  it("locks the changes field while sending and preserves newer text if the parent closes and reopens", async () => {
    let resolveFirst!: (accepted: boolean) => void;
    const onRequestChanges = vi.fn(
      () => new Promise<boolean>((resolve) => { resolveFirst = resolve; }),
    );
    const [reviewOpen, setReviewOpen] = createSignal(true);
    render(() => (
      <BlueprintReviewModal
        reviewOpen={reviewOpen()}
        initialView="preview"
        selectedBlueprintPath={BLUEPRINT_PATH}
        blueprintName="Test blueprint"
        projectId="project-1"
        appStore={appStore}
        roots={roots}
        error={null}
        warning={null}
        awaitingApproval
        canApprove
        changed={false}
        choiceTransitions={[]}
        onClose={vi.fn()}
        onOpenInFiles={vi.fn()}
        onDocumentSessionChange={vi.fn()}
        onApprove={vi.fn()}
        onChoiceTransition={vi.fn()}
        onRequestChanges={onRequestChanges}
      />
    ));

    screen.getByTestId("blueprint-review-request-changes").click();
    const input = (await screen.findByTestId(
      "blueprint-review-changes-input",
    )) as HTMLTextAreaElement;
    flush(() => fireEvent.input(input, { target: { value: "First revision request" } }));
    screen.getByTestId("blueprint-review-changes-send").click();
    flush();

    expect(onRequestChanges).toHaveBeenCalledWith("First revision request");
    expect(input.disabled).toBe(true);

    // Parent closes and reopens the modal while the first request is still in flight.
    setReviewOpen(false);
    flush();
    setReviewOpen(true);
    flush();

    screen.getByTestId("blueprint-review-request-changes").click();
    const reopenedInput = (await screen.findByTestId(
      "blueprint-review-changes-input",
    )) as HTMLTextAreaElement;
    flush(() => fireEvent.input(reopenedInput, { target: { value: "Newer revision request" } }));

    resolveFirst(true);
    await Promise.resolve();
    await Promise.resolve();
    flush();

    expect(reopenedInput.value).toBe("Newer revision request");
    expect(screen.getByTestId("blueprint-review-changes-form")).toBeTruthy();
  });

  it("disables approve when the blueprint document target is unavailable", () => {
    const { onApprove } = renderModal({ roots: [], canApprove: true });
    expect(screen.getByText("The blueprint file is unavailable.")).toBeTruthy();
    const button = screen.getByTestId("blueprint-review-approve") as HTMLButtonElement;
    expect(button.disabled).toBe(true);
    button.click();
    expect(onApprove).not.toHaveBeenCalled();
  });
});
