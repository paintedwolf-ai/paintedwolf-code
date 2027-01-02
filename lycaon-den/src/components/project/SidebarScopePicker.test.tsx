import { stubClient } from "../../test/client-fixture.ts";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { SidebarScopePicker } from "./SidebarScopePicker.tsx";
import {
  getDeletedLines,
  getMarkMyEdits,
  getSidebarScope,
  isComparisonOff,
  resetFilesStagePaneForTests,
  setComparisonOff,
  setSidebarScope,
} from "../../files/review/review-pane.ts";
import {
  resetScopeResolutionForTests,
  resolveScope,
} from "../../files/tree/scope-resolution.ts";
import { resetWalkForTests } from "../../files/walk/walk-store.ts";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { workingFileFixture } from "../../files/review/review-lens-fixtures.ts";
import {
  requestedFirstTimeTips,
  resetFirstTimeTipRequestsForTests,
} from "../../first-time-tips/first-time-tips-service.ts";
import { resetFirstTimeTipsPrefsForTests } from "../../settings/system/first-time-tips-prefs.ts";

function clickScopeControl(element: HTMLElement): void {
  fireEvent.click(element);
  flush();
}

function mockClient(overrides: Partial<LycaonClient> = {}): LycaonClient {
  return stubClient({
    listProjectSourcePins: vi.fn().mockResolvedValue({ pins: [] }),
    createProjectSourcePin: vi.fn().mockResolvedValue({
      id: "pin-new",
      project_id: "p1",
      label: "Before the big refactor",
      created_ts: "2026-07-30T00:00:00Z",
    }),
    deleteProjectSourcePin: vi.fn().mockResolvedValue(undefined),
    ...overrides,
  });
}

// Seed addressable effects for the mark projection.
async function seedScope(
  files: Array<{ rootId: string; path: string }>,
): Promise<void> {
  const client = mockClient({
    listProjectSourceWalk: vi.fn().mockResolvedValue({
      baseline: "presentation",
      files: files.map((item) => ({
        ...workingFileFixture(item.path),
        root_id: item.rootId,
      })),
      git_changes: [],
      commands: [],
      turns: [],
      commit_available: true,
    }),
  });
  await resolveScope("p1", client, null);
}

// current_turn is the source-ledger ordinal.
function mockAppStore(
  currentTurn = 1,
  session: { id?: string; title?: string } = {},
): AppStore {
  return {
    state: {
      currentSession: {
        id: session.id ?? "s1",
        title: session.title ?? "Focus",
        status: "idle",
        current_turn: currentTurn,
      },
      messages: [],
      workers: [],
    },
  } as unknown as AppStore;
}

describe("SidebarScopePicker", () => {
  afterEach(() => {
    cleanup();
    resetFilesStagePaneForTests();
    resetScopeResolutionForTests();
    resetWalkForTests();
    resetFirstTimeTipRequestsForTests();
    resetFirstTimeTipsPrefsForTests(undefined, false);
  });

  it.each([false, true])("hydrates a restored pin label after delayed loading while comparison off is %s", async (off) => {
    setSidebarScope("p1", { kind: "pin", pinId: "pin-1" });
    setComparisonOff("p1", off);
    let finish!: (value: Awaited<ReturnType<LycaonClient["listProjectSourcePins"]>>) => void;
    const api = mockClient({
      listProjectSourcePins: vi.fn(() => new Promise<Awaited<ReturnType<LycaonClient["listProjectSourcePins"]>>>((resolve) => { finish = resolve; })),
    });
    render(() => <SidebarScopePicker projectId="p1" client={api} appStore={mockAppStore()} />);
    const trigger = screen.getByTestId("sidebar-scope-picker");
    expect(trigger.getAttribute("aria-label")).toBe(off ? "Scope: Off" : "Scope: Saved pin");
    finish({ pins: [{ id: "pin-1", project_id: "p1", label: "Before café refactor", created_at: "2026-09-12T00:00:00Z" }] });
    await waitFor(() => expect(getSidebarScope("p1")).toEqual({ kind: "pin", pinId: "pin-1", label: "Before café refactor" }));
    expect(trigger.getAttribute("aria-label")).toBe(off ? "Scope: Off" : "Scope: Before café refactor");
    expect(isComparisonOff("p1")).toBe(off);
  });

  it("introduces review scope when rendered and opens the menu on click", () => {
    resetFirstTimeTipsPrefsForTests({ enabled: true, dismissed: [] });
    render(() => (
      <SidebarScopePicker
        projectId="p1"
        client={mockClient()}
        appStore={mockAppStore()}
      />
    ));
    const trigger = screen.getByTestId("sidebar-scope-picker");
    expect(requestedFirstTimeTips()).toContain("files-review-scope");

    clickScopeControl(trigger);
    expect(screen.getByTestId("sidebar-scope-picker-menu")).toBeTruthy();
  });

  it("is present with no session activity and opens both modes' entries", async () => {
    await seedScope([{ rootId: "r1", path: "README.md" }]);
    render(() => (
      <SidebarScopePicker
        projectId="p1"
        client={mockClient()}
        appStore={mockAppStore()}
      />
    ));
    const btn = screen.getByTestId("sidebar-scope-picker");
    expect(btn.getAttribute("aria-expanded")).toBe("false");
    expect(btn.getAttribute("aria-label")).toContain("New since you looked");
    expect(screen.getByTestId("sidebar-scope-picker-eye")).toBeTruthy();
    clickScopeControl(btn);
    expect(btn.getAttribute("aria-expanded")).toBe("true");
    await waitFor(() =>
      expect(screen.getByTestId("sidebar-scope-picker-menu")).toBeTruthy(),
    );
    const menu = screen.getByTestId("sidebar-scope-picker-menu");
    expect(menu.dataset.denAnchoredSurface).toBeTruthy();
    expect(
      menu.classList.contains("den-sidebar-scope-picker__menu"),
    ).toBe(true);
    expect(
      menu.querySelector(".den-sidebar-scope-picker__menu-list"),
    ).toBeTruthy();
    expect(screen.getByTestId("sidebar-scope-opt-new")).toBeTruthy();
    expect(screen.getByTestId("sidebar-scope-opt-commit")).toBeTruthy();
    fireEvent.keyDown(document, { key: "Escape" });
    flush();
    expect(btn.getAttribute("aria-expanded")).toBe("false");
  });

  it("offers five scope choices, with Off last and no ordered-review entry", async () => {
    render(() => (
      <SidebarScopePicker
        projectId="p1"
        client={mockClient()}
        appStore={mockAppStore()}
      />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    const menu = screen.getByTestId("sidebar-scope-picker-menu");
    const ids = [...menu.querySelectorAll("[data-testid^='sidebar-scope-opt-']")]
      .map((el) => el.getAttribute("data-testid"));
    expect(ids).toEqual([
      "sidebar-scope-opt-new",
      "sidebar-scope-opt-turn",
      "sidebar-scope-opt-chat",
      "sidebar-scope-opt-commit",
      "sidebar-scope-opt-off",
    ]);
  });

  it("keeps the comparison panel open while switching scopes", async () => {
    render(() => (
      <SidebarScopePicker
        projectId="p1"
        client={mockClient()}
        appStore={mockAppStore()}
      />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    clickScopeControl(screen.getByTestId("sidebar-scope-opt-turn"));
    expect(screen.getByTestId("sidebar-scope-picker-menu")).toBeTruthy();
    expect(getSidebarScope("p1")).toEqual({ kind: "turn" });
    clickScopeControl(screen.getByTestId("sidebar-scope-opt-new"));
    expect(screen.getByTestId("sidebar-scope-picker-menu")).toBeTruthy();
    expect(getSidebarScope("p1")).toEqual({ kind: "new" });
  });

  it("saves and selects a snapshot in one click", async () => {
    const client = mockClient();
    render(() => (
      <SidebarScopePicker
        projectId="p1"
        client={client}
        appStore={mockAppStore()}
      />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    clickScopeControl(screen.getByTestId("sidebar-scope-pin-current"));
    await waitFor(() =>
      expect(client.createProjectSourcePin).toHaveBeenCalledWith("p1", {
        label: expect.stringMatching(/^Snapshot /),
      }),
    );
    expect(getSidebarScope("p1")).toEqual({
      kind: "pin",
      pinId: "pin-new",
      label: "Before the big refactor",
    });
    expect(screen.getByTestId("sidebar-scope-picker-menu")).toBeTruthy();
  });

  it("explains when a snapshot is waiting on repository inventory", async () => {
    const client = mockClient({
      createProjectSourcePin: vi.fn().mockRejectedValue(
        new LycaonApiError(
          "source inventory is still being prepared",
          409,
          "source_inventory_pending",
        ),
      ),
    });
    render(() => (
      <SidebarScopePicker
        projectId="p1"
        client={client}
        appStore={mockAppStore()}
      />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    clickScopeControl(screen.getByTestId("sidebar-scope-pin-current"));
    expect(await screen.findByTestId("sidebar-scope-pin-error")).toBeTruthy();
  });

  it("removes a saved snapshot and falls back from its active comparison", async () => {
    const client = mockClient({
      listProjectSourcePins: vi.fn().mockResolvedValue({
        pins: [
          {
            id: "pin-1",
            project_id: "p1",
            label: "Before the refactor",
            created_ts: "2026-07-30T00:00:00Z",
          },
        ],
      }),
    });
    setSidebarScope("p1", {
      kind: "pin",
      pinId: "pin-1",
      label: "Before the refactor",
    });
    render(() => (
      <SidebarScopePicker
        projectId="p1"
        client={client}
        appStore={mockAppStore()}
      />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    const remove = await screen.findByTestId(
      "sidebar-scope-remove-pin-pin-1",
    );
    expect(remove.getAttribute("aria-label")).toContain("Before the refactor");
    clickScopeControl(remove);

    await waitFor(() =>
      expect(client.deleteProjectSourcePin).toHaveBeenCalledWith(
        "p1",
        "pin-1",
      ),
    );
    await waitFor(() =>
      expect(
        screen.queryByTestId("sidebar-scope-opt-pin-pin-1"),
      ).toBeNull(),
    );
    expect(getSidebarScope("p1")).toEqual({ kind: "new" });
    expect(screen.getByTestId("sidebar-scope-picker-menu")).toBeTruthy();
  });

  it("takes a pin out of the list before the host confirms and restores it if refused", async () => {
    let refuse!: (error: Error) => void;
    const client = mockClient({
      listProjectSourcePins: vi.fn().mockResolvedValue({
        pins: [
          {
            id: "pin-1",
            project_id: "p1",
            label: "Before the refactor",
            created_ts: "2026-07-30T00:00:00Z",
          },
        ],
      }),
      deleteProjectSourcePin: vi.fn(
        () => new Promise<void>((_resolve, fail) => { refuse = fail; }),
      ),
    });
    render(() => (
      <SidebarScopePicker
        projectId="p1"
        client={client}
        appStore={mockAppStore()}
      />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    clickScopeControl(await screen.findByTestId("sidebar-scope-remove-pin-pin-1"));

    expect(screen.queryByTestId("sidebar-scope-opt-pin-pin-1")).toBeNull();

    refuse(new Error("offline"));
    expect(await screen.findByTestId("sidebar-scope-opt-pin-pin-1")).toBeTruthy();
  });

  it("loads retained pins one page at a time", async () => {
    setSidebarScope("p1", { kind: "pin", pinId: "pin-older" });
    const first = {
      id: "pin-newer",
      project_id: "p1",
      label: "Newer pin",
      created_ts: "2026-07-31T00:00:00Z",
    };
    const older = {
      id: "pin-older",
      project_id: "p1",
      label: "Older pin",
      created_ts: "2026-07-30T00:00:00Z",
    };
    const list = vi.fn().mockImplementation(
      async (_projectId: string, opts?: { cursor?: string }) =>
        opts?.cursor === "next" ? { pins: [older] } : { pins: [first], next_cursor: "next" },
    );
    const api = mockClient({ listProjectSourcePins: list });
    render(() => (
      <SidebarScopePicker projectId="p1" client={api} appStore={mockAppStore()} />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    await screen.findByTestId("sidebar-scope-opt-pin-pin-newer");
    expect(screen.queryByTestId("sidebar-scope-opt-pin-pin-older")).toBeNull();

    clickScopeControl(screen.getByTestId("sidebar-scope-load-older-pins"));
    await screen.findByTestId("sidebar-scope-opt-pin-pin-older");
    expect(screen.getByTestId("sidebar-scope-picker").getAttribute("aria-label")).toBe("Scope: Older pin");
    expect(list).toHaveBeenLastCalledWith("p1", { cursor: "next" });
    expect(screen.queryByTestId("sidebar-scope-load-older-pins")).toBeNull();
  });

  it("turns the comparison off and back on from the same menu", async () => {
    setSidebarScope("p1", { kind: "commit" });
    render(() => (
      <SidebarScopePicker
        projectId="p1"
        client={mockClient()}
        appStore={mockAppStore()}
      />
    ));
    const btn = screen.getByTestId("sidebar-scope-picker");
    clickScopeControl(btn);
    clickScopeControl(screen.getByTestId("sidebar-scope-opt-off"));

    expect(isComparisonOff("p1")).toBe(true);
    expect(btn.getAttribute("aria-label")).toBe("Scope: Off");
    expect(
      screen.getByTestId("sidebar-scope-opt-off").getAttribute("aria-pressed"),
    ).toBe("true");
    // Off retains the stored scope without selecting it.
    expect(getSidebarScope("p1")).toEqual({ kind: "commit" });
    expect(
      screen
        .getByTestId("sidebar-scope-opt-commit")
        .getAttribute("aria-pressed"),
    ).toBe("false");

    clickScopeControl(screen.getByTestId("sidebar-scope-opt-new"));
    expect(isComparisonOff("p1")).toBe(false);
    expect(btn.getAttribute("aria-label")).toBe("Scope: New since you looked");
    expect(
      screen.getByTestId("sidebar-scope-opt-off").getAttribute("aria-pressed"),
    ).toBe("false");
  });

  it("leaves the person's edits unmarked until they check Mark my edits", () => {
    setSidebarScope("p1", { kind: "new" });
    render(() => (
      <SidebarScopePicker projectId="p1" client={mockClient()} appStore={mockAppStore()} />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    const row = screen.getByTestId("sidebar-scope-mark-my-edits");
    const control = screen.getByTestId("sidebar-scope-mark-my-edits-control") as HTMLInputElement;
    expect(row.textContent?.trim()).toBe("Mark my edits");
    expect(control.checked).toBe(false);

    clickScopeControl(control);
    expect(getMarkMyEdits("p1")).toBe(true);
    expect(control.checked).toBe(true);
  });

  it("marks every change under the commit comparison", () => {
    setSidebarScope("p1", { kind: "commit" });
    render(() => (
      <SidebarScopePicker projectId="p1" client={mockClient()} appStore={mockAppStore()} />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    const control = screen.getByTestId("sidebar-scope-mark-my-edits-control") as HTMLInputElement;
    expect(control.disabled).toBe(true);
    expect(control.checked).toBe(true);
    expect(screen.getByTestId("sidebar-scope-mark-my-edits").dataset.tip).toBe(
      "Git doesn’t record who made a change, so every change is marked",
    );
  });

  it("folds deleted lines by default and switches them in place", () => {
    setSidebarScope("p1", { kind: "new" });
    render(() => (
      <SidebarScopePicker projectId="p1" client={mockClient()} appStore={mockAppStore()} />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    const folded = screen.getByTestId("sidebar-scope-deleted-lines-folded");
    const inPlace = screen.getByTestId("sidebar-scope-deleted-lines-inplace");
    expect(folded.getAttribute("aria-pressed")).toBe("true");

    clickScopeControl(inPlace);
    expect(getDeletedLines("p1")).toBe("inplace");
    expect(inPlace.getAttribute("aria-pressed")).toBe("true");
    expect(screen.getByTestId("sidebar-scope-deleted-lines").textContent).toContain(
      "Shown above the lines that replaced them.",
    );
  });

  it("leaves the turn number to the host, which resolves the chat's current turn", async () => {
    setSidebarScope("p1", { kind: "new" });
    render(() => (
      <SidebarScopePicker
        projectId="p1"
        client={mockClient()}
        appStore={mockAppStore(7)}
      />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    clickScopeControl(screen.getByTestId("sidebar-scope-opt-turn"));
    expect(getSidebarScope("p1")).toEqual({ kind: "turn" });
  });

  it("keeps ledger comparisons available while disabling Git when unavailable", async () => {
    setSidebarScope("p1", { kind: "new" });
    render(() => (
      <SidebarScopePicker
        projectId="p1"
        client={mockClient()}
        appStore={mockAppStore(0)}
      />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    const turn = screen.getByTestId("sidebar-scope-opt-turn");
    const commit = screen.getByTestId("sidebar-scope-opt-commit");
    expect(turn.getAttribute("disabled")).toBeNull();
    expect(commit.getAttribute("disabled")).toBe("");

    clickScopeControl(turn);
    expect(getSidebarScope("p1")).toEqual({ kind: "turn" });

    clickScopeControl(commit);
    expect(getSidebarScope("p1")).toEqual({ kind: "turn" });
  });

  it("offers no session list and names the selected chat as the subject", async () => {
    render(() => (
      <SidebarScopePicker
        projectId="p1"
        client={mockClient()}
        appStore={mockAppStore(1, { title: "Fix auth flow" })}
      />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    expect(screen.queryByTestId("sidebar-scope-opt-session-s1")).toBeNull();
    expect(
      screen.getByTestId("sidebar-scope-picker-subject").textContent,
    ).toContain("Fix auth flow");
  });

  it("scopes the whole chat to the selection, with no id to pick", async () => {
    render(() => (
      <SidebarScopePicker
        projectId="p1"
        client={mockClient()}
        appStore={mockAppStore(3, { id: "s9", title: "Fix auth flow" })}
      />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    clickScopeControl(screen.getByTestId("sidebar-scope-opt-chat"));
    expect(getSidebarScope("p1")).toEqual({ kind: "session" });
    expect(
      screen.getByTestId("sidebar-scope-picker").getAttribute("aria-label"),
    ).toBe("Scope: Everything in this chat");
  });

  it("keeps a chat choice when another chat is selected, since it names none", async () => {
    const [session, setSession] = createSignal({ id: "s1", title: "Focus" });
    const store = {
      get state() {
        return {
          currentSession: {
            id: session().id,
            title: session().title,
            status: "idle",
            current_turn: 4,
          },
          messages: [],
          workers: [],
        };
      },
    } as unknown as AppStore;
    render(() => (
      <SidebarScopePicker projectId="p1" client={mockClient()} appStore={store} />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    clickScopeControl(screen.getByTestId("sidebar-scope-opt-turn"));

    setSession({ id: "s2", title: "Refactor store" });
    await waitFor(() =>
      expect(screen.getByTestId("sidebar-scope-picker-subject").textContent).toContain("Refactor store"),
    );
    expect(getSidebarScope("p1")).toEqual({ kind: "turn" });
  });

  it("disables chat choices when no chat is selected", async () => {
    const store = { state: { currentSession: null, messages: [], workers: [] } } as unknown as AppStore;
    render(() => (
      <SidebarScopePicker projectId="p1" client={mockClient()} appStore={store} />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    expect(screen.getByTestId("sidebar-scope-opt-turn").getAttribute("disabled")).toBe("");
    expect(screen.getByTestId("sidebar-scope-opt-chat").getAttribute("disabled")).toBe("");
  });
});

describe("the scope picker", () => {
  afterEach(() => {
    cleanup();
    resetFilesStagePaneForTests();
    resetScopeResolutionForTests();
    resetWalkForTests();
  });

  it("keeps Walk out of the comparison menu", async () => {
    render(() => (
      <SidebarScopePicker projectId="p1" client={mockClient()} appStore={mockAppStore()} />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    await waitFor(() => expect(screen.getByTestId("sidebar-scope-picker-menu")).toBeTruthy());
    expect(screen.queryByTestId("sidebar-scope-opt-step")).toBeNull();
    expect(screen.getByTestId("sidebar-scope-opt-new")).toBeTruthy();
    expect(screen.getByTestId("sidebar-scope-opt-off")).toBeTruthy();
  });


  it('renders a load error, not "No pins yet", when the pin read fails', async () => {
    // A read failure does not establish an empty pin list.
    const api = mockClient({
      listProjectSourcePins: vi.fn().mockRejectedValue(new Error("sidecar restarting")),
    });
    render(() => (
      <SidebarScopePicker projectId="p1" client={api} appStore={mockAppStore()} />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    await screen.findByTestId("sidebar-scope-pins-load-error");
    expect(screen.queryByTestId("sidebar-scope-pins-empty")).toBeNull();
  });

  it('says "No pins yet" only after a load proved the project has none', async () => {
    render(() => (
      <SidebarScopePicker projectId="p1" client={mockClient()} appStore={mockAppStore()} />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    await waitFor(() => expect(screen.getByTestId("sidebar-scope-pins-empty")).toBeTruthy());
    expect(screen.queryByTestId("sidebar-scope-pins-load-error")).toBeNull();
  });

  it("merges a late initial pin list and cursor with a newly created pin", async () => {
    let finishInitial!: (
      value: Awaited<ReturnType<LycaonClient["listProjectSourcePins"]>>,
    ) => void;
    const api = mockClient({
      listProjectSourcePins: vi.fn(
        () =>
          new Promise<Awaited<ReturnType<LycaonClient["listProjectSourcePins"]>>>(
            (resolve) => {
              finishInitial = resolve;
            },
          ),
      ),
    });
    render(() => (
      <SidebarScopePicker projectId="p1" client={api} appStore={mockAppStore()} />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    clickScopeControl(screen.getByTestId("sidebar-scope-pin-current"));
    await waitFor(() =>
      expect(getSidebarScope("p1")).toEqual({
        kind: "pin",
        pinId: "pin-new",
        label: "Before the big refactor",
      }),
    );

    finishInitial({
      pins: [
        {
          id: "pin-older-1",
          project_id: "p1",
          label: "Older pin 1",
          created_at: "2026-07-29T00:00:00Z",
        },
        {
          id: "pin-older-2",
          project_id: "p1",
          label: "Older pin 2",
          created_at: "2026-07-28T00:00:00Z",
        },
      ],
      next_cursor: "cursor-page-2",
    });
    await waitFor(() => {
      expect(screen.getByTestId("sidebar-scope-opt-pin-pin-new")).toBeTruthy();
      expect(screen.getByTestId("sidebar-scope-opt-pin-pin-older-1")).toBeTruthy();
      expect(screen.getByTestId("sidebar-scope-opt-pin-pin-older-2")).toBeTruthy();
      expect(screen.getByTestId("sidebar-scope-load-older-pins")).toBeTruthy();
    });
    expect(screen.queryByTestId("sidebar-scope-pins-empty")).toBeNull();
  });

  it("preserves an in-flight older page and resets loading when creating a pin", async () => {
    type PinsPage = Awaited<ReturnType<LycaonClient["listProjectSourcePins"]>>;
    let finishOlder!: (value: PinsPage) => void;
    const api = mockClient({
      listProjectSourcePins: vi.fn((_projectId: string, opts?: { cursor?: string }): Promise<PinsPage> => {
        if (!opts?.cursor) {
          return Promise.resolve({
            pins: [
              {
                id: "pin-1",
                project_id: "p1",
                label: "First pin",
                created_at: "2026-07-29T00:00:00Z",
              },
            ],
            next_cursor: "cursor-2",
          });
        }
        return new Promise<PinsPage>((resolve) => {
          finishOlder = resolve;
        });
      }),
    });
    render(() => (
      <SidebarScopePicker projectId="p1" client={api} appStore={mockAppStore()} />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    await screen.findByTestId("sidebar-scope-opt-pin-pin-1");

    const loadOlderBtn = screen.getByTestId("sidebar-scope-load-older-pins") as HTMLButtonElement;
    clickScopeControl(loadOlderBtn);
    await waitFor(() => expect(finishOlder).toBeDefined());
    expect(loadOlderBtn.disabled).toBe(true);
    expect(loadOlderBtn.textContent).toContain("Loading");

    clickScopeControl(screen.getByTestId("sidebar-scope-pin-current"));
    await waitFor(() =>
      expect(screen.getByTestId("sidebar-scope-opt-pin-pin-new")).toBeTruthy(),
    );

    finishOlder({
      pins: [
        {
          id: "pin-2",
          project_id: "p1",
          label: "Second page pin",
          created_at: "2026-07-28T00:00:00Z",
        },
      ],
      next_cursor: "cursor-3",
    });

    await waitFor(() => {
      expect(screen.getByTestId("sidebar-scope-opt-pin-pin-new")).toBeTruthy();
      expect(screen.getByTestId("sidebar-scope-opt-pin-pin-1")).toBeTruthy();
      expect(screen.getByTestId("sidebar-scope-opt-pin-pin-2")).toBeTruthy();
      const btn = screen.getByTestId("sidebar-scope-load-older-pins") as HTMLButtonElement;
      expect(btn.disabled).toBe(false);
      expect(btn.textContent).toContain("Load older pins");
    });
  });

  it("resets older-pins loading and ignores the stale page when the project changes mid-load", async () => {
    type PinsPage = Awaited<ReturnType<LycaonClient["listProjectSourcePins"]>>;
    let finishOlderP1!: (value: PinsPage) => void;
    const api = mockClient({
      listProjectSourcePins: vi.fn((projectId: string, opts?: { cursor?: string }): Promise<PinsPage> => {
        if (projectId === "p1" && !opts?.cursor) {
          return Promise.resolve({
            pins: [
              {
                id: "pin-p1-1",
                project_id: "p1",
                label: "Project one first pin",
                created_at: "2026-07-29T00:00:00Z",
              },
            ],
            next_cursor: "p1-cursor-2",
          });
        }
        if (projectId === "p1" && opts?.cursor === "p1-cursor-2") {
          return new Promise<PinsPage>((resolve) => {
            finishOlderP1 = resolve;
          });
        }
        return Promise.resolve({
          pins: [
            {
              id: "pin-p2-1",
              project_id: "p2",
              label: "Project two first pin",
              created_at: "2026-07-29T00:00:00Z",
            },
          ],
          next_cursor: "p2-cursor-2",
        });
      }),
    });
    const [projectId, setProjectId] = createSignal("p1");
    render(() => (
      <SidebarScopePicker projectId={projectId()} client={api} appStore={mockAppStore()} />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    await screen.findByTestId("sidebar-scope-opt-pin-pin-p1-1");

    clickScopeControl(screen.getByTestId("sidebar-scope-load-older-pins"));
    await waitFor(() => expect(finishOlderP1).toBeDefined());

    setProjectId("p2");
    flush();

    await waitFor(() => {
      expect(screen.getByTestId("sidebar-scope-opt-pin-pin-p2-1")).toBeTruthy();
      const btn = screen.getByTestId("sidebar-scope-load-older-pins") as HTMLButtonElement;
      expect(btn.disabled).toBe(false);
      expect(btn.textContent).toContain("Load older pins");
    });

    finishOlderP1({
      pins: [
        {
          id: "pin-p1-old",
          project_id: "p1",
          label: "Project one stale older pin",
          created_at: "2026-07-27T00:00:00Z",
        },
      ],
    });
    await Promise.resolve();
    await Promise.resolve();
    flush();

    expect(screen.queryByTestId("sidebar-scope-opt-pin-pin-p1-old")).toBeNull();
    expect(screen.getByTestId("sidebar-scope-opt-pin-pin-p2-1")).toBeTruthy();
    const btn = screen.getByTestId("sidebar-scope-load-older-pins") as HTMLButtonElement;
    expect(btn.disabled).toBe(false);
  });

  it("does not resurrect a pin removed while an older page is loading", async () => {
    type PinsPage = Awaited<ReturnType<LycaonClient["listProjectSourcePins"]>>;
    let finishOlder!: (value: PinsPage) => void;
    const api = mockClient({
      listProjectSourcePins: vi.fn((_projectId: string, opts?: { cursor?: string }): Promise<PinsPage> => {
        if (!opts?.cursor) {
          return Promise.resolve({
            pins: [
              {
                id: "pin-1",
                project_id: "p1",
                label: "First pin",
                created_at: "2026-07-30T00:00:00Z",
              },
              {
                id: "pin-2",
                project_id: "p1",
                label: "Second pin",
                created_at: "2026-07-29T00:00:00Z",
              },
            ],
            next_cursor: "cursor-2",
          });
        }
        return new Promise<PinsPage>((resolve) => {
          finishOlder = resolve;
        });
      }),
    });
    render(() => (
      <SidebarScopePicker projectId="p1" client={api} appStore={mockAppStore()} />
    ));
    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    await screen.findByTestId("sidebar-scope-opt-pin-pin-2");

    clickScopeControl(screen.getByTestId("sidebar-scope-load-older-pins"));
    await waitFor(() => expect(finishOlder).toBeDefined());

    clickScopeControl(screen.getByTestId("sidebar-scope-remove-pin-pin-2"));
    expect(screen.queryByTestId("sidebar-scope-opt-pin-pin-2")).toBeNull();

    finishOlder({
      pins: [
        {
          id: "pin-2",
          project_id: "p1",
          label: "Second pin",
          created_at: "2026-07-29T00:00:00Z",
        },
        {
          id: "pin-3",
          project_id: "p1",
          label: "Third pin",
          created_at: "2026-07-28T00:00:00Z",
        },
      ],
    });

    await screen.findByTestId("sidebar-scope-opt-pin-pin-3");
    expect(screen.queryByTestId("sidebar-scope-opt-pin-pin-2")).toBeNull();
    expect(screen.getByTestId("sidebar-scope-opt-pin-pin-1")).toBeTruthy();
  });

  it("resets the pin button after a successful pin so another snapshot can be saved", async () => {
    let finishFirst!: (value: Awaited<ReturnType<LycaonClient["createProjectSourcePin"]>>) => void;
    const createProjectSourcePin = vi.fn()
      .mockImplementationOnce(
        () =>
          new Promise<Awaited<ReturnType<LycaonClient["createProjectSourcePin"]>>>((resolve) => {
            finishFirst = resolve;
          }),
      )
      .mockResolvedValueOnce({
        id: "pin-second",
        project_id: "p1",
        label: "Second snapshot",
        created_at: "2026-07-31T00:01:00Z",
      });
    const client = mockClient({ createProjectSourcePin });
    render(() => (
      <SidebarScopePicker projectId="p1" client={client} appStore={mockAppStore()} />
    ));

    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    const pinButton = screen.getByTestId("sidebar-scope-pin-current") as HTMLButtonElement;
    clickScopeControl(pinButton);

    expect(pinButton.disabled).toBe(true);
    expect(pinButton.textContent).toContain("Saving pin");

    finishFirst({
      id: "pin-first",
      project_id: "p1",
      label: "First snapshot",
      created_at: "2026-07-31T00:00:00Z",
    });

    await waitFor(() => {
      expect(screen.getByTestId("sidebar-scope-opt-pin-pin-first")).toBeTruthy();
      expect(pinButton.disabled).toBe(false);
      expect(pinButton.textContent).toContain("Pin current state");
    });

    clickScopeControl(pinButton);
    await waitFor(() => {
      expect(createProjectSourcePin).toHaveBeenCalledTimes(2);
      expect(screen.getByTestId("sidebar-scope-opt-pin-pin-second")).toBeTruthy();
      expect(pinButton.disabled).toBe(false);
      expect(pinButton.textContent).toContain("Pin current state");
    });
    expect(getSidebarScope("p1")).toEqual({
      kind: "pin",
      pinId: "pin-second",
      label: "Second snapshot",
    });
  });

  it("resets the pin button after a failed pin so the user can retry", async () => {
    const createProjectSourcePin = vi.fn()
      .mockRejectedValueOnce(new Error("temporary failure"))
      .mockResolvedValueOnce({
        id: "pin-retry",
        project_id: "p1",
        label: "Retried snapshot",
        created_at: "2026-07-31T00:02:00Z",
      });
    const client = mockClient({ createProjectSourcePin });
    render(() => (
      <SidebarScopePicker projectId="p1" client={client} appStore={mockAppStore()} />
    ));

    clickScopeControl(screen.getByTestId("sidebar-scope-picker"));
    const pinButton = screen.getByTestId("sidebar-scope-pin-current") as HTMLButtonElement;
    clickScopeControl(pinButton);

    await waitFor(() => {
      expect(screen.getByTestId("sidebar-scope-pin-error")).toBeTruthy();
      expect(pinButton.disabled).toBe(false);
      expect(pinButton.textContent).toContain("Pin current state");
    });

    clickScopeControl(pinButton);
    await waitFor(() => {
      expect(createProjectSourcePin).toHaveBeenCalledTimes(2);
      expect(screen.getByTestId("sidebar-scope-opt-pin-pin-retry")).toBeTruthy();
      expect(screen.queryByTestId("sidebar-scope-pin-error")).toBeNull();
      expect(pinButton.disabled).toBe(false);
      expect(pinButton.textContent).toContain("Pin current state");
    });
  });
});
