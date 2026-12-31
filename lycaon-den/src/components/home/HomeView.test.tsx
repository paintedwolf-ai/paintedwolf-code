import { assertNamedControl } from "../../test/controls.ts";
import { afterEach, beforeEach, describe, expect, it, vi, onTestFinished } from "vitest";
import { applyWebEngineFact } from "../../platform/desktop/webkit-atspi-workaround.ts";
import { loadFailed, loaded } from "../../store/load-state.ts";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { ALL_PROJECTS_PAGE_SIZE } from "../../home/home-model.ts";
import type { ProjectSummary } from "../../project/project-summary.ts";
import { syncChatPrefsFromSnapshot } from "../../settings/chat/chat-prefs.ts";
import { getAppStateSnapshot, resetAppStateSnapshotForTests, setAppStateSnapshot } from "../../store/app-state-snapshot.ts";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import type { ResidentPresence } from "../../ui/resident-surfaces.ts";
import type { SessionMode } from "../../api/types.ts";
import type { FrozenComposition } from "../../home/home-composition.ts";
import type { HomeIdeaAttachment } from "../../home/idea-attachments.ts";
import type { DroppedItem } from "../../platform/files/file-drop.ts";
import { resetHomeLaunchesForTest } from "../../test/home-launch-fixture.ts";
import { memoryHomeOutbox } from "../../home/launch/home-outbox-memory.ts";

const intakeHooks = vi.hoisted(() => ({
  intakeOverride: null as
    | ((items: readonly DroppedItem[], existing: readonly HomeIdeaAttachment[]) => Promise<HomeIdeaAttachment[]>)
    | null,
  revoked: [] as HomeIdeaAttachment[],
}));

vi.mock("../../home/idea-attachments.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../home/idea-attachments.ts")>();
  return {
    ...actual,
    intakeHomeIdeaDrop: (items: readonly DroppedItem[], existing: readonly HomeIdeaAttachment[]) =>
      intakeHooks.intakeOverride ? intakeHooks.intakeOverride(items, existing) : actual.intakeHomeIdeaDrop(items, existing),
    revokeHomeIdeaAttachment: (item: HomeIdeaAttachment) => {
      intakeHooks.revoked.push(item);
      actual.revokeHomeIdeaAttachment(item);
    },
  };
});

import { ConfirmDestructiveHost } from "../ConfirmDestructiveDialog.tsx";
import { HomeView } from "./HomeView.tsx";

type Submitted = FrozenComposition & { mode: SessionMode };

beforeEach(() => {
  intakeHooks.intakeOverride = null;
  intakeHooks.revoked = [];
  resetAppStateSnapshotForTests();
  syncChatPrefsFromSnapshot();
  resetHomeLaunchesForTest(memoryHomeOutbox());
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

function setDefaultMode(mode: SessionMode) {
  setAppStateSnapshot({ ...getAppStateSnapshot(), chat: { defaultSessionMode: mode } });
  syncChatPrefsFromSnapshot();
}

function stubSummary(i: number): ProjectSummary {
  return {
    id: `p${i}`,
    displayName: `Project ${i}`,
    folders: [],
    primaryFolder: null,
    folderLabel: "No folder",
    sessionCount: 0,
    chatCountLabel: "0 chats",
    lastActivityLabel: "new",
    lastActivityAtMs: null,
    starred: false,
    isDraft: false,
    coverArtifactId: null,
    coverRootSessionId: null,
  };
}

const homeHandlers = {
  onSubmitIdea: () => undefined,
  onOpenFolder: () => undefined,
  onCloneRepo: () => undefined,
  onOpenProject: () => undefined,
  onToggleStar: () => undefined,
  onRename: () => undefined,
  onAttachFolder: () => undefined,
  onPromote: () => undefined,
  onDelete: () => undefined,
};

it("prepares the selected Home mode when the engine connects", async () => {
  setDefaultMode("agent");
  const prepareHomeStart = vi.fn().mockResolvedValue(undefined);
  const [connected, setConnected] = createSignal(false);
  render(() => <HomeView summaries={[]} section="recents" registry={loaded(null)}
    preparationClient={connected() ? { prepareHomeStart } : null} {...homeHandlers} />);
  expect(prepareHomeStart).not.toHaveBeenCalled();
  setConnected(true);
  await vi.waitFor(() => expect(prepareHomeStart).toHaveBeenCalledExactlyOnceWith({ mode: "agent" }, expect.any(AbortSignal)));
  const signal = prepareHomeStart.mock.calls.at(0)?.[1] as AbortSignal;
  setConnected(false);
  await vi.waitFor(() => expect(signal.aborted).toBe(true));
});

describe("HomeView missing provider config", () => {
  it("renders the shared provider card and invokes the handler", () => {
    const onOpenProviders = vi.fn();
    const { getByTestId, queryByTestId } = render(() => (
      <HomeView
        summaries={[]}
        section="recents"
        registry={loaded(null)}
        providerGap="no_provider"
        onOpenProviders={onOpenProviders}
        {...homeHandlers}
      />
    ));
    expect(getByTestId("no-provider-banner")).toBeTruthy();
    fireEvent.click(getByTestId("no-provider-open-settings"));
    expect(onOpenProviders).toHaveBeenCalledTimes(1);
    // Teaching CTA remains independent of the card.
    expect(queryByTestId("home-teaching")).toBeTruthy();
  });

  // The two halves of the config need different instructions.
  it("asks for a model, not a provider, when a provider is already ready", () => {
    const { getByTestId } = render(() => (
      <HomeView
        summaries={[]}
        section="recents"
        registry={loaded(null)}
        providerGap="no_default_model"
        onOpenProviders={() => undefined}
        {...homeHandlers}
      />
    ));
    expect(getByTestId("no-provider-title-model")).toBeTruthy();
  });

  it("omits the card when config is complete", () => {
    const { queryByTestId } = render(() => (
      <HomeView summaries={[]} section="recents" registry={loaded(null)} {...homeHandlers} />
    ));
    expect(queryByTestId("no-provider-banner")).toBeNull();
  });
});

describe("HomeView idea submission", () => {
  it("resets Home to the configured mode after sending an idea", async () => {
    const onSubmitIdea = vi.fn((_draft: Submitted) => undefined);
    const [presence, setPresence] = createSignal<ResidentPresence>("active");
    render(() => <ResidentPresenceProvider presence={presence()}>
      <HomeView summaries={[]} section="recents" registry={loaded(null)} {...homeHandlers} onSubmitIdea={onSubmitIdea} />
    </ResidentPresenceProvider>);
    const input = screen.getByTestId("home-idea-input") as HTMLTextAreaElement;
    const ask = screen.getByRole("radio", { name: "Ask" });
    fireEvent.click(ask);
    fireEvent.input(input, { target: { value: "First question" } });
    flush();
    fireEvent.click(screen.getByTestId("home-idea-send"));
    await vi.waitFor(() => expect(input.value).toBe(""));
    expect(ask.getAttribute("aria-checked")).toBe("false");
    fireEvent.input(input, { target: { value: "Second question" } });
    flush();
    fireEvent.click(screen.getByTestId("home-idea-send"));
    await vi.waitFor(() => expect(input.value).toBe(""));
    expect(onSubmitIdea.mock.calls.map(([draft]) => draft.mode)).toEqual(["ask", "agent"]);

    setPresence("idle");
    setDefaultMode("ask");
    setPresence("active");
    flush();
    expect(screen.getByRole("radio", { name: "Ask" }).getAttribute("aria-checked")).toBe("true");
  });

  it("keeps a typed draft's mode across preference changes until it is sent", () => {
    setDefaultMode("ask");
    const [presence, setPresence] = createSignal<ResidentPresence>("active");
    const onSubmitIdea = vi.fn((_draft: Submitted) => undefined);
    render(() => <ResidentPresenceProvider presence={presence()}>
      <HomeView summaries={[]} section="recents" registry={loaded(null)} {...homeHandlers} onSubmitIdea={onSubmitIdea} />
    </ResidentPresenceProvider>);
    const input = screen.getByTestId("home-idea-input") as HTMLTextAreaElement;
    const ask = screen.getByRole("radio", { name: "Ask" });
    fireEvent.input(input, { target: { value: "Keep this draft" } });
    setPresence("idle");
    setDefaultMode("agent");
    setPresence("active");
    flush();
    expect(ask.getAttribute("aria-checked")).toBe("true");
    fireEvent.click(screen.getByTestId("home-idea-send"));
    expect(onSubmitIdea).toHaveBeenCalledOnce();
    expect(onSubmitIdea.mock.calls[0]?.[0]).toMatchObject({ text: "Keep this draft", mode: "ask", attachments: [] });
    expect(input.value).toBe("");
    expect(screen.getByRole("radio", { name: "Agent" }).getAttribute("aria-checked")).toBe("true");
  });

  it("restores a saved idea's mode before handing it to a chat", async () => {
    const onSubmitIdea = vi.fn((_draft: Submitted) => undefined);
    render(() => (
      <HomeView
        summaries={[]}
        section="recents"
        registry={loaded(null)}
        {...homeHandlers}
        restoredComposition={() => ({
          id: "saved-idea", revision: 1, text: "Saved question", mode: "ask", chips: [], updatedAt: 1,
        })}
        onSubmitIdea={onSubmitIdea}
      />
    ));

    const input = screen.getByTestId("home-idea-input") as HTMLTextAreaElement;
    await vi.waitFor(() => expect(input.value).toBe("Saved question"));
    expect(screen.getByRole("radio", { name: "Ask" }).getAttribute("aria-checked")).toBe("true");
    fireEvent.click(screen.getByTestId("home-idea-send"));
    expect(onSubmitIdea.mock.calls[0]?.[0]).toMatchObject({ compositionId: "saved-idea", text: "Saved question", mode: "ask" });
    expect(screen.getByRole("radio", { name: "Agent" }).getAttribute("aria-checked")).toBe("true");
  });

  it("keeps pointer focus and the input node while fading the empty hint", () => {
    vi.useFakeTimers();
    render(() => <HomeView summaries={[]} section="recents" registry={loaded(null)} {...homeHandlers} />);
    const input = screen.getByTestId("home-idea-input") as HTMLTextAreaElement;
    const group = screen.getByRole("radiogroup", { name: "Session mode" });
    const ask = screen.getByRole("radio", { name: "Ask" });
    const agent = screen.getByRole("radio", { name: "Agent" });
    expect(group.nextElementSibling).toBe(screen.getByTestId("home-idea-send"));
    const thumb = group.querySelector(".den-browse-segment-thumb");
    expect(thumb).not.toBeNull();

    const press = (segment: HTMLElement) => {
      const event = new Event("pointerdown", { bubbles: true, cancelable: true });
      segment.dispatchEvent(event);
      expect(event.defaultPrevented).toBe(true);
      fireEvent.click(segment);
      flush();
    };

    input.focus();
    press(ask);
    expect(document.activeElement).toBe(input);
    expect(screen.getByTestId("home-idea-input")).toBe(input);
    expect(screen.getByRole("radiogroup", { name: "Session mode" })).toBe(group);
    expect(group.querySelector(".den-browse-segment-thumb")).toBe(thumb);
    expect(input.placeholder).toBe("Describe your idea…");
    expect(input.hasAttribute("data-hint-out")).toBe(true);
    vi.advanceTimersByTime(120);
    flush();
    expect(input.placeholder).toBe("Ask a question…");
    expect(input.hasAttribute("data-hint-out")).toBe(false);

    input.blur();
    press(agent);
    expect(document.activeElement).toBe(document.body);
    fireEvent.input(input, { target: { value: "Keep the text" } });
    flush();
    expect(input.placeholder).toBe("Describe your idea…");
    expect(input.value).toBe("Keep the text");

    agent.focus();
    fireEvent.keyDown(agent, { key: "ArrowRight" });
    flush();
    expect(document.activeElement).toBe(ask);
    expect(input.placeholder).toBe("Ask a question…");
  });

  it("swaps the drawn hint immediately under reduced motion", () => {
    vi.stubGlobal("matchMedia", vi.fn(() => ({ matches: true })));
    applyWebEngineFact({ engine: "webkitgtk", version: "2.54.1" });
    onTestFinished(() => applyWebEngineFact(null));
    render(() => <HomeView summaries={[]} section="recents" registry={loaded(null)} {...homeHandlers} />);
    fireEvent.click(screen.getByRole("radio", { name: "Ask" }));
    flush();
    const hint = document.querySelector(".home-view__idea-hint");
    expect(hint?.textContent).toBe("Ask a question…");
    expect(hint?.hasAttribute("data-hint-out")).toBe(false);
  });

  it("shows the idea hint as the field's placeholder without the WebKitGTK workaround", () => {
    render(() => <HomeView summaries={[]} section="recents" registry={loaded(null)} {...homeHandlers} onSubmitIdea={vi.fn()} />);
    const input = screen.getByTestId("home-idea-input") as HTMLTextAreaElement;
    expect(input.getAttribute("placeholder")).toBe("Describe your idea…");
    expect(input.hasAttribute("aria-label")).toBe(false);
    expect(document.querySelector(".home-view__idea-hint")).toBeNull();
  });

  it("draws the idea hint while the field is empty under the WebKitGTK workaround", () => {
    applyWebEngineFact({ engine: "webkitgtk", version: "2.54.1" });
    onTestFinished(() => applyWebEngineFact(null));
    render(() => <HomeView summaries={[]} section="recents" registry={loaded(null)} {...homeHandlers} onSubmitIdea={vi.fn()} />);
    const input = screen.getByTestId("home-idea-input") as HTMLTextAreaElement;
    expect(input.hasAttribute("placeholder")).toBe(false);
    expect(input.getAttribute("aria-label")).toBe("Describe your idea");
    expect(document.querySelector(".home-view__idea-hint")?.textContent).toBe("Describe your idea…");
    fireEvent.input(input, { target: { value: "An orchard notebook" } });
    flush();
    expect(document.querySelector(".home-view__idea-hint")).toBeNull();
  });

  it("hands the idea over in one update: Home is empty when the handler runs", () => {
    let seen: { text: string; value: string } | undefined;
    const onSubmitIdea = vi.fn((draft: Submitted) => {
      seen = { text: draft.text, value: (screen.getByTestId("home-idea-input") as HTMLTextAreaElement).value };
    });
    render(() => <HomeView summaries={[]} section="recents" registry={loaded(null)} {...homeHandlers} onSubmitIdea={onSubmitIdea} />);
    const input = screen.getByTestId("home-idea-input") as HTMLTextAreaElement;
    fireEvent.input(input, { target: { value: "  Build a tic tac game with AI I can beat  " } });
    fireEvent.keyDown(input, { key: "Enter" });
    expect(seen).toEqual({ text: "Build a tic tac game with AI I can beat", value: "" });
    expect(input.value).toBe("");
    expect(input.disabled).toBe(false);
  });

  it("consumes one composition revision per deliberate submission", () => {
    const onSubmitIdea = vi.fn((_draft: Submitted) => undefined);
    render(() => <HomeView summaries={[]} section="recents" registry={loaded(null)} {...homeHandlers} onSubmitIdea={onSubmitIdea} />);
    const input = screen.getByTestId("home-idea-input") as HTMLTextAreaElement;
    fireEvent.input(input, { target: { value: "Build a release dashboard" } });
    for (const composition of [{ isComposing: true }, { keyCode: 229 }]) {
      fireEvent.keyDown(input, { key: "Enter", ...composition });
    }
    fireEvent.keyDown(input, { key: "Enter", shiftKey: true });
    expect(onSubmitIdea).not.toHaveBeenCalled();

    fireEvent.keyDown(input, { key: "Enter" });
    fireEvent.keyDown(input, { key: "Enter", repeat: true });
    fireEvent.click(screen.getByTestId("home-idea-send"));
    expect(onSubmitIdea).toHaveBeenCalledTimes(1);

    // The same words typed again are a new, deliberate idea.
    fireEvent.input(input, { target: { value: "Build a release dashboard" } });
    fireEvent.keyDown(input, { key: "Enter" });
    expect(onSubmitIdea).toHaveBeenCalledTimes(2);
    const [first, second] = onSubmitIdea.mock.calls.map(([draft]) => draft);
    expect(first?.compositionId).not.toBe(second?.compositionId);
  });

  it("ignores empty input", () => {
    const onSubmitIdea = vi.fn();
    render(() => <HomeView summaries={[]} section="recents" registry={loaded(null)} {...homeHandlers} onSubmitIdea={onSubmitIdea} />);
    const input = screen.getByTestId("home-idea-input") as HTMLTextAreaElement;
    fireEvent.input(input, { target: { value: "   " } });
    fireEvent.keyDown(input, { key: "Enter" });
    expect(onSubmitIdea).not.toHaveBeenCalled();
  });
});

describe("HomeView all projects list", () => {
  it("paginates when more than one page of projects", () => {
    const summaries = Array.from({ length: ALL_PROJECTS_PAGE_SIZE + 3 }, (_, i) => ({
      ...stubSummary(i),
      displayName: `Item ${String(i).padStart(2, "0")}`,
    }));
    const { getByTestId, queryByTestId } = render(() => (
      <HomeView summaries={summaries} section="all" registry={loaded(null)} {...homeHandlers} />
    ));
    expect(getByTestId("home-list")).toBeTruthy();
    expect(getByTestId("project-list-row-p0")).toBeTruthy();
    expect(queryByTestId(`project-list-row-p${ALL_PROJECTS_PAGE_SIZE}`)).toBeNull();
    expect(getByTestId("home-list-pager")).toBeTruthy();
    fireEvent.click(getByTestId("home-list-pager-next"));
    flush();
    expect(getByTestId(`project-list-row-p${ALL_PROJECTS_PAGE_SIZE}`)).toBeTruthy();
    expect(queryByTestId("project-list-row-p0")).toBeNull();
  });

  it("hides the pager when everything fits on one page", () => {
    const summaries = [stubSummary(0), stubSummary(1)];
    const { getByTestId, queryByTestId } = render(() => (
      <HomeView summaries={summaries} section="all" registry={loaded(null)} {...homeHandlers} />
    ));
    expect(getByTestId("home-list")).toBeTruthy();
    expect(queryByTestId("home-list-pager")).toBeNull();
  });

  it("includes drafts in all projects with draft badge and promote/discard actions", () => {
    const onOpenProject = vi.fn(), onPromote = vi.fn(), onDelete = vi.fn();
    const summaries = [stubSummary(0), { ...stubSummary(1), id: "d1", displayName: "Draft Idea", isDraft: true }];
    const { getByTestId, queryByTestId } = render(() => (
      <HomeView summaries={summaries} section="all" registry={loaded(null)} {...homeHandlers} onOpenProject={onOpenProject} onPromote={onPromote} onDelete={onDelete} />
    ));
    expect(getByTestId("project-list-row-p0")).toBeTruthy();
    expect(getByTestId("project-list-row-d1")).toBeTruthy();
    expect(queryByTestId("project-list-draft-p0")).toBeNull();
    expect(getByTestId("project-list-draft-d1").textContent).toBe("Draft");
    fireEvent.click(screen.getByText("Draft Idea"));
    expect(onOpenProject).toHaveBeenCalledWith("d1");
    fireEvent.click(getByTestId("project-list-menu-d1"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("project-list-promote-d1"), "menuitem"));
    expect(onPromote).toHaveBeenCalledWith("d1");
    fireEvent.click(getByTestId("project-list-menu-d1"));
    flush();
    const discardBtn = assertNamedControl(screen.getByTestId("project-list-delete-d1"), "menuitem");
    expect(discardBtn.textContent).toBe("Discard draft");
    fireEvent.click(discardBtn);
    expect(onDelete).toHaveBeenCalledWith("d1");
  });

  it("multi-selects and runs bulk star / delete", async () => {
    const onToggleStar = vi.fn();
    const onDelete = vi.fn();
    const summaries = [stubSummary(0), stubSummary(1), stubSummary(2)];
    const { getByTestId, queryByTestId, findByTestId } = render(() => (
      <>
        <ConfirmDestructiveHost />
        <HomeView
          summaries={summaries}
          section="all"
          registry={loaded(null)}
          {...homeHandlers}
          onToggleStar={onToggleStar}
          onDelete={onDelete}
        />
      </>
    ));
    expect(queryByTestId("home-list-toolbar")).toBeNull();
    fireEvent.click(getByTestId("project-list-select-p0"));
    fireEvent.click(getByTestId("project-list-select-p2"));
    expect(await findByTestId("home-list-toolbar")).toBeTruthy();
    fireEvent.click(getByTestId("home-list-bulk-star"));
    expect(onToggleStar).toHaveBeenCalledWith("p0", true);
    expect(onToggleStar).toHaveBeenCalledWith("p2", true);
    const askToDelete = async () => {
      fireEvent.click(getByTestId("home-list-overflow-trigger"));
      // Overflow menu portals to document.body — query via screen.
      fireEvent.click(await screen.findByTestId("home-list-bulk-delete"));
      await screen.findByTestId("confirm-destructive-dialog");
    };
    const checked = (id: string) => (getByTestId(`project-list-select-${id}`) as HTMLInputElement).checked;

    await askToDelete();
    fireEvent.click(screen.getByTestId("confirm-destructive-cancel"));
    await vi.waitFor(() => expect(screen.queryByTestId("confirm-destructive-dialog")).toBeNull());
    expect(onDelete).not.toHaveBeenCalled();
    expect([checked("p0"), checked("p2")]).toEqual([true, true]);

    // A project selected while the question is open was not part of it.
    await askToDelete();
    fireEvent.click(getByTestId("project-list-select-p1"));
    flush();
    expect(onDelete).not.toHaveBeenCalled();
    fireEvent.click(screen.getByTestId("confirm-destructive-ok"));
    await vi.waitFor(() => expect(onDelete).toHaveBeenCalled());
    expect(onDelete.mock.calls).toEqual([["p0", { confirmed: true }], ["p2", { confirmed: true }]]);
    await vi.waitFor(() => expect([checked("p0"), checked("p1"), checked("p2")]).toEqual([false, true, false]));
  });

  it("triggers deletion for a single project without preliminary modal", () => {
    const onDelete = vi.fn();
    const confirmSpy = vi.spyOn(window, "confirm");
    const summaries = [stubSummary(0)];
    const { getByTestId } = render(() => (
      <HomeView
        summaries={summaries}
        section="recents"
        registry={loaded(null)}
        {...homeHandlers}
        onDelete={onDelete}
      />
    ));
    fireEvent.click(getByTestId("project-card-menu-p0"));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("project-card-delete-p0"), "menuitem"));
    expect(onDelete).toHaveBeenCalledWith("p0");
    expect(confirmSpy).not.toHaveBeenCalled();
    confirmSpy.mockRestore();
  });

  it("sorts the list when column headers are clicked", () => {
    const summaries = [
      stubSummary(0),
      { ...stubSummary(1), displayName: "Alpha", id: "alpha" },
      { ...stubSummary(2), displayName: "Zulu", id: "zulu" },
    ];
    const { getByTestId, getAllByTestId } = render(() => (
      <HomeView summaries={summaries} section="all" registry={loaded(null)} {...homeHandlers} />
    ));
    fireEvent.click(getByTestId("home-list-sort-name"));
    flush();
    let ids = getAllByTestId(/project-list-row-/).map((el) => el.getAttribute("data-testid"));
    expect(ids).toEqual([
      "project-list-row-alpha",
      "project-list-row-p0",
      "project-list-row-zulu",
    ]);
    fireEvent.click(getByTestId("home-list-sort-name"));
    flush();
    ids = getAllByTestId(/project-list-row-/).map((el) => el.getAttribute("data-testid"));
    expect(ids).toEqual([
      "project-list-row-zulu",
      "project-list-row-p0",
      "project-list-row-alpha",
    ]);
  });

  it("selects the whole page from the header checkbox", async () => {
    const summaries = [stubSummary(0), stubSummary(1)];
    const { getByTestId, findByTestId } = render(() => (
      <HomeView summaries={summaries} section="all" registry={loaded(null)} {...homeHandlers} />
    ));
    fireEvent.click(getByTestId("home-list-select-page"));
    expect(await findByTestId("home-list-toolbar")).toBeTruthy();
    expect((getByTestId("project-list-select-p0") as HTMLInputElement).checked).toBe(true);
    expect((getByTestId("project-list-select-p1") as HTMLInputElement).checked).toBe(true);
  });

  it("never greets a user whose registry failed to load as brand new", () => {
    // Only loaded-empty signals first-run; a failed read shows the failure.
    render(() => (
      <HomeView
        summaries={[]}
        section="recents"
        registry={loadFailed(new Error("sidecar unreachable"))}
        {...homeHandlers}
      />
    ));
    expect(screen.queryByTestId("home-teaching")).toBeNull();
    expect(screen.getByTestId("home-empty").textContent).toMatch(/couldn.t load/i);
  });

  it("shows first-run teaching only for a settled, empty registry", () => {
    render(() => <HomeView summaries={[]} section="recents" registry={loaded(null)} {...homeHandlers} />);
    expect(screen.getByTestId("home-teaching")).toBeTruthy();
  });

  it("shows section empty hint instead of first-run teaching on recents when only drafts exist", () => {
    const summaries = [{ ...stubSummary(1), id: "d1", isDraft: true }];
    render(() => <HomeView summaries={summaries} section="recents" registry={loaded(null)} {...homeHandlers} />);
    expect(screen.queryByTestId("home-teaching")).toBeNull();
    expect(screen.getByTestId("home-empty").textContent).toBe("No projects yet.");
  });
});


describe("HomeView project identity", () => {
  // The card (recents) and row (all) surfaces name their controls per project id.
  const renameTestId = (section: "recents" | "all") =>
    section === "recents" ? "project-card-rename-p1" : "project-list-rename-p1";
  const renameField = (section: "recents" | "all") =>
    assertNamedControl(screen.getByTestId(renameTestId(section)), "textbox");
  const projectMenuTrigger = (section: "recents" | "all") =>
    assertNamedControl(
      screen.getByTestId(
        section === "recents" ? "project-card-menu-p1" : "project-list-menu-p1",
      ),
      "button",
    );

  it.each(["recents", "all"] as const)("removes and recreates a project safely in %s", (section) => {
    const [summaries, setSummaries] = createSignal([stubSummary(1), stubSummary(2)]);
    render(() => <HomeView summaries={summaries()} section={section} registry={loaded(null)} {...homeHandlers} />);
    fireEvent.click(projectMenuTrigger(section));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("rename"), "menuitem"));
    flush();
    fireEvent.input(renameField(section), { target: { value: "Unsubmitted name" } });
    setSummaries([stubSummary(2)]);
    flush();
    expect(screen.queryByTestId(renameTestId(section))).toBeNull();
    expect(screen.queryByText("Project 1")).toBeNull();
    setSummaries([{ ...stubSummary(1), displayName: "Recreated project" }, stubSummary(2)]);
    flush();
    expect(screen.getByText("Recreated project")).toBeTruthy();
    expect(screen.queryByTestId(renameTestId(section))).toBeNull();
  });

  it.each(["recents", "all"] as const)("keeps an unfinished rename through %s refresh and reorder", (section) => {
    const [summaries, setSummaries] = createSignal([stubSummary(1), stubSummary(2)]);
    const onRename = vi.fn();
    render(() => <HomeView summaries={summaries()} section={section} registry={loaded(null)} {...homeHandlers} onRename={onRename} />);
    fireEvent.click(projectMenuTrigger(section));
    flush();
    fireEvent.click(assertNamedControl(screen.getByTestId("rename"), "menuitem"));
    flush();
    const input = renameField(section) as HTMLInputElement;
    fireEvent.input(input, { target: { value: "Unsaved café rename" } });
    setSummaries([{ ...stubSummary(2), lastActivityAtMs: 999 }, { ...stubSummary(1), displayName: "Host updated name" }]);
    flush();
    expect(renameField(section)).toBe(input);
    expect(input.value).toBe("Unsaved café rename");
    expect(onRename).not.toHaveBeenCalled();
    fireEvent.keyDown(input, { key: "Enter" });
    expect(onRename).toHaveBeenCalledWith("p1", "Unsaved café rename");
  });
});

describe("HomeView draft intake identity", () => {
  function pasteFile(target: HTMLElement, file: File) {
    const event = new Event("paste", { bubbles: true, cancelable: true });
    Object.defineProperty(event, "clipboardData", {
      value: { files: [file], items: [{ kind: "file", getAsFile: () => file }] },
    });
    target.dispatchEvent(event);
  }

  function makeAttachment(id: string, name: string): HomeIdeaAttachment {
    return {
      id,
      kind: "web-file",
      name,
      file: new File(["bytes"], name, { type: "image/png" }),
      mime: "image/png",
      byteLength: 5,
      previewUrl: `blob:${id}`,
    };
  }

  it("discards and revokes stale intake after submit without clearing or contaminating the next draft", async () => {
    setDefaultMode("agent");
    let resolveIntake!: (items: HomeIdeaAttachment[]) => void;
    let intakeStarted = false;
    intakeHooks.intakeOverride = () => {
      intakeStarted = true;
      return new Promise<HomeIdeaAttachment[]>((resolve) => {
        resolveIntake = resolve;
      });
    };
    const submitted: Submitted[] = [];
    render(() => (
      <HomeView
        summaries={[]}
        section="recents"
        registry={loaded(null)}
        {...homeHandlers}
        onSubmitIdea={(draft) => submitted.push(draft)}
      />
    ));

    const input = screen.getByTestId("home-idea-input") as HTMLTextAreaElement;
    pasteFile(input, new File(["a"], "stale.png", { type: "image/png" }));
    await waitFor(() => expect(intakeStarted).toBe(true));
    fireEvent.input(input, { target: { value: "First draft" } });
    flush();
    fireEvent.click(screen.getByTestId("home-idea-send"));
    flush();
    expect(submitted).toHaveLength(1);
    expect(submitted[0]?.text).toBe("First draft");
    expect(submitted[0]?.attachments).toEqual([]);

    // User starts typing the next draft before the first draft's intake settles.
    fireEvent.input(input, { target: { value: "Second draft" } });
    flush();

    const stale = makeAttachment("att-stale", "stale.png");
    resolveIntake([stale]);
    await waitFor(() => expect(intakeHooks.revoked).toContain(stale));

    // Next draft text is preserved and does not inherit stale attachment.
    expect(input.value).toBe("Second draft");
    expect(screen.queryByTestId("home-idea-attachment-chip")).toBeNull();

    fireEvent.click(screen.getByTestId("home-idea-send"));
    flush();
    expect(submitted).toHaveLength(2);
    expect(submitted[1]?.text).toBe("Second draft");
    expect(submitted[1]?.attachments).toEqual([]);
  });

  it("preserves same-draft intake completion including after a no-op submit attempt", async () => {
    setDefaultMode("agent");
    let resolveIntake!: (items: HomeIdeaAttachment[]) => void;
    let intakeStarted = false;
    intakeHooks.intakeOverride = () => {
      intakeStarted = true;
      return new Promise<HomeIdeaAttachment[]>((resolve) => {
        resolveIntake = resolve;
      });
    };
    const submitted: Submitted[] = [];
    render(() => (
      <HomeView
        summaries={[]}
        section="recents"
        registry={loaded(null)}
        {...homeHandlers}
        onSubmitIdea={(draft) => submitted.push(draft)}
      />
    ));

    const input = screen.getByTestId("home-idea-input") as HTMLTextAreaElement;
    pasteFile(input, new File(["a"], "keep.png", { type: "image/png" }));
    await waitFor(() => expect(intakeStarted).toBe(true));

    // Empty submit attempt is a no-op and must not rotate the active draft identity.
    fireEvent.keyDown(input, { key: "Enter" });
    flush();
    expect(submitted).toHaveLength(0);

    const kept = makeAttachment("att-keep", "keep.png");
    resolveIntake([kept]);
    await waitFor(() => expect(screen.queryByTestId("home-idea-attachment-chip")).not.toBeNull());
    expect(intakeHooks.revoked).not.toContain(kept);

    fireEvent.click(screen.getByTestId("home-idea-send"));
    flush();
    expect(submitted).toHaveLength(1);
    expect(submitted[0]?.attachments.map((a) => a.name)).toEqual(["keep.png"]);
  });
});
