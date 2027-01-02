// @vitest-environment jsdom
import { createSignal, flush } from "solid-js";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { EMPTY_APP_STATE_V1 } from "../../../shared/app-state-types.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { LycaonClient } from "../../api/client.ts";
import { StandingWatchRunHistory } from "./StandingWatchRunHistory.tsx";
import type {
  ActionDescriptor,
  AgentWatch,
  StandingWatch,
  WatchRun,
} from "../../api/types.ts";
import type { ToolPartView } from "../../chat/tool/tool-part-model.ts";
import { ChatTabChromeProvider } from "../../chat/composer/chat-tab-chrome.tsx";
import { projectScope, noticeScopeKey } from "../../notices/notice-scope.ts";
import { createNoticeStore } from "../../notices/notice-store.ts";
import {
  openRunningStage,
  registerOpenRunningStageSink,
  resetOpenRunningForTests,
} from "../../platform/navigation/open-running.ts";
import {
  applyProjectBackgroundSnapshot,
  resetProjectBackgroundForTests,
} from "../../project/project-background-store.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { createPrimaryRootLookup, PrimaryRootContext } from "../shell/shell-scope.ts";
import { createProjectsStore } from "../../store/projects-store.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { seedFromExistingStandingWatch, buildEditorSeedFromAgentWatch } from "../../watches/watch-schedule-preview.ts";
import { draftFromSeed, normalizeDraft } from "../../watches/watch-draft.ts";
import { viewerTimeZone } from "../../watches/watch-format.ts";
import { mountStandingWatchNotices } from "../../watches/mount-standing-watch-notices.ts";
import {
  deleteProjectStandingWatchAction,
  pauseProjectStandingWatchAction,
  resumeProjectStandingWatchAction,
  runProjectStandingWatchNowAction,
  setSessionWatchDeliveryAction,
  updateProjectStandingWatchAction,
} from "../../watches/watches-actions.ts";
import {
  applyWatchUpdatedEvent,
  invalidateWatchesForReconnect,
  projectWatchesFor,
  refreshProjectWatches,
  refreshSessionWatches,
  retainProjectWatchesProject,
  sessionWatchesFor,
  upsertAgentWatchInStore,
  upsertStandingWatchInStore,
} from "../../watches/watches-store.ts";
import { ActionCard } from "../action/ActionCard.tsx";
import { ChatTabRail } from "../nav/ChatTabRail.tsx";
import { ChatTopChromeStack } from "../nav/ChatTopChromeStack.tsx";
import { ProjectContextZone } from "../nav/ProjectContextZone.tsx";
import { ProjectRunningView } from "../project/ProjectRunningView.tsx";
import { createActivityActions } from "./activity-actions.ts";
import { ActivityLiveSection } from "./ActivityLiveSection.tsx";
import type { ConditionDraft } from "../../watches/watch-conditions.ts";
import { StandingWatchEditor } from "./StandingWatchEditor.tsx";
import { StandingWatchConditionFields } from "./StandingWatchConditionFields.tsx";
import { createWatchProposalSlot } from "./WatchProposalStack.tsx";

const PROJ_ID = "00000000-0000-4000-8000-000000000001";
const SESS_ID = "00000000-0000-4000-8000-000000000002";
const OWNER_ID = "00000000-0000-4000-8000-000000000003";

function makeAgentWatch(overrides: Partial<AgentWatch> = {}): AgentWatch {
  return {
    watch_id: "00000000-0000-4000-8000-000000000101",
    handle: "watch-1",
    owner_kind: "session",
    project_id: PROJ_ID,
    session_id: SESS_ID,
    conditions: [{ kind: "timer", every_minutes: 90 }],
    condition_summary: "Every 90 minutes",
    delivery: "collect",
    repeat: true,
    derived: false,
    keepable: true,
    state: "live",
    revision: 1,
    expires_at: new Date(Date.now() + 86400000).toISOString(),
    created_at: "2026-04-20T10:00:00Z",
    updated_at: "2026-04-20T10:00:00Z",
    ...overrides,
  };
}

function makeStandingWatch(
  overrides: Partial<StandingWatch> = {},
): StandingWatch {
  return {
    watch_id: "00000000-0000-4000-8000-000000000201",
    project_id: PROJ_ID,
    owner_person_id: OWNER_ID,
    name: "Release check",
    prompt: "Verify release branch tests\nReport failures",
    conditions: [{ kind: "timer", every_minutes: 10_080 }],
    condition_summary: "Every week",
    min_gap_minutes: 15,
    target: { kind: "new_chat" },
    workflow_id: "default",
    model_id: "mock:fast",
    run_spend_limit_nano_usd: 2_000_000_000,
    allow_unpriced: false,
    daily_run_cap: 8,
    time_zone: "UTC",
    state: "enabled",
    next_run_at: "2026-04-27T10:00:00Z",
    last_outcome: "completed",
    revision: 1,
    created_at: "2026-04-20T10:00:00Z",
    updated_at: "2026-04-20T10:00:00Z",
    ...overrides,
  };
}

describe("standing watch run history", () => {
  it("loads each cursor once and ignores a page from the previously selected watch", async () => {
    const first = makeStandingWatch();
    const second = makeStandingWatch({ watch_id: "second-watch", name: "Second watch" });
    const [watch, setWatch] = createSignal(first);
    const run = (owner: StandingWatch, id: string, timestamp: string): WatchRun => ({
      sequence: 1, watch_state: owner.state, run_id: id, watch_id: owner.watch_id, watch_name: owner.name, project_id: owner.project_id,
      status: "completed", scheduled_at: timestamp, created_at: timestamp, missed_count: 0,
      spend_limit_nano_usd: owner.run_spend_limit_nano_usd, allow_unpriced: false,
    });
    type Page = Awaited<ReturnType<LycaonClient["listWatchRuns"]>>;
    let resolveOldPage!: (page: Page) => void;
    let resolveFinalPage!: (page: Page) => void;
    const oldPage = new Promise<Page>(resolve => { resolveOldPage = resolve; });
    const finalPage = new Promise<Page>(resolve => { resolveFinalPage = resolve; });
    const listWatchRuns = vi.fn<LycaonClient["listWatchRuns"]>()
      .mockResolvedValueOnce({ runs: [run(first, "first", "2026-11-10T13:00:00Z")], next_cursor: "first-cursor" })
      .mockReturnValueOnce(oldPage)
      .mockResolvedValueOnce({ runs: [run(second, "latest", "2026-11-09T13:00:00Z")], next_cursor: "second-cursor" })
      .mockRejectedValueOnce(new Error("Page unavailable"))
      .mockReturnValueOnce(finalPage);
    const client = stubClient({ listWatchRuns });
    render(() => <StandingWatchRunHistory projectId={PROJ_ID} watch={watch()} client={() => client} onOpenSession={vi.fn()} />);

    const more = await screen.findByRole("button", { name: "Load older runs" });
    flush(() => {
      fireEvent.click(more);
      fireEvent.click(more);
    });
    expect((more as HTMLButtonElement).disabled).toBe(true);
    expect(listWatchRuns).toHaveBeenCalledTimes(2);
    expect(listWatchRuns).toHaveBeenLastCalledWith(PROJ_ID, first.watch_id, { cursor: "first-cursor", limit: 20 });

    flush(() => setWatch(second));
    await screen.findByTestId("standing-watch-history-row-latest");
    resolveOldPage({ runs: [run(first, "stale", "2026-11-08T13:00:00Z")], next_cursor: "stale-cursor" });
    await oldPage;
    expect(screen.queryByTestId("standing-watch-history-row-stale")).toBeNull();

    fireEvent.click(await screen.findByRole("button", { name: "Load older runs" }));
    expect(listWatchRuns).toHaveBeenLastCalledWith(PROJ_ID, second.watch_id, { cursor: "second-cursor", limit: 20 });
    await screen.findByRole("alert");
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(listWatchRuns).toHaveBeenCalledTimes(5);
    expect(listWatchRuns).toHaveBeenLastCalledWith(PROJ_ID, second.watch_id, { cursor: "second-cursor", limit: 20 });
    const older = run(second, "older", "2026-11-07T13:00:00Z");
    const middle = run(second, "middle", "2026-11-08T13:00:00Z");
    resolveFinalPage({ runs: [
      older,
      { ...older, missed_count: 3, sequence: 4 },
      middle,
      run(first, "foreign", "2026-11-06T13:00:00Z"),
      { ...run(second, "wrong-project", "2026-11-10T13:00:00Z"), project_id: "other-project" },
    ] });
    await screen.findByTestId("standing-watch-history-row-older");
    expect(screen.getByTestId("standing-watch-history-missed-older").textContent).toContain("3");
    expect(screen.queryByTestId("standing-watch-history-row-foreign")).toBeNull();
    expect(screen.queryByTestId("standing-watch-history-row-wrong-project")).toBeNull();
    const rows = screen.getByTestId("standing-watch-history-list").querySelectorAll("li");
    expect([...rows].map(row => row.dataset.testid)).toEqual([
      "standing-watch-history-row-latest",
      "standing-watch-history-row-middle",
      "standing-watch-history-row-older",
    ]);
    expect(screen.queryByRole("button", { name: "Load older runs" })).toBeNull();
  });
});

describe("SW10 watches, proposals, transcript controls, and Activity", () => {
  beforeEach(() => {
    resetAppStateSnapshotForTests({ ...EMPTY_APP_STATE_V1 });
    retainProjectWatchesProject(null);
    resetProjectBackgroundForTests();
    resetOpenRunningForTests();
  });

  function editWatch(existing: StandingWatch, client: LycaonClient) {
    upsertStandingWatchInStore(existing);
    const saved = vi.fn();
    render(() => <StandingWatchEditor projectId={PROJ_ID} seed={seedFromExistingStandingWatch(existing)}
      existingWatch={existing} client={() => client} canSave onSaved={saved} onCancel={vi.fn()}
      onDiscard={vi.fn()} onReload={vi.fn()} />);
    return { form: screen.getByTestId("standing-watch-editor"), saved };
  }

  it("estimates the daily limit of an unchanged spend with a fraction of a cent", () => {
    editWatch(makeStandingWatch({ run_spend_limit_nano_usd: 125_000_000, daily_run_cap: 8 }), stubClient({}));
    expect(screen.getByTestId("standing-watch-ceiling").textContent).toBe("Estimated limit $1 a day");
  });

  it("keeps invalid drafts editable and submits only reviewed changes after a host refusal", async () => {
    const existing = makeStandingWatch({ revision: 13, model_id: "", conditions: [{ kind: "timer", every_minutes: 60 }] });
    const updated = { ...existing, daily_run_cap: 3, run_spend_limit_nano_usd: 100_000_000, revision: 14 };
    const updateStandingWatch = vi.fn().mockRejectedValueOnce(new Error("Unavailable")).mockResolvedValueOnce(updated);
    const { form, saved } = editWatch(existing, stubClient({ updateStandingWatch }));
    const cents = screen.getByLabelText<HTMLInputElement>("Spend per run (USD)");
    const cap = screen.getByLabelText<HTMLInputElement>("Daily run cap");
    const ceiling = screen.getByTestId("standing-watch-ceiling");
    expect(ceiling.textContent).toContain("$16");
    fireEvent.input(cents, { target: { value: "" } });
    flush();
    expect(ceiling.textContent).toBe("");
    fireEvent.submit(form);
    await waitFor(() => expect(document.activeElement).toBe(cents));
    expect(cents.getAttribute("aria-describedby")).toBe(screen.getByTestId("standing-watch-editor-error").id);
    expect(updateStandingWatch).not.toHaveBeenCalled();
    fireEvent.input(cents, { target: { value: "0.10" } });
    fireEvent.input(cap, { target: { value: "3" } });
    flush();
    expect(ceiling.textContent).toContain("$0.3");
    fireEvent.click(screen.getByTestId("standing-watch-next-runs").querySelector("button")!);
    flush();
    const zone = screen.getByTestId<HTMLInputElement>("standing-watch-timezone-input");
    fireEvent.input(zone, { target: { value: "" } });
    flush();
    fireEvent.submit(form);
    await waitFor(() => expect(document.activeElement).toBe(zone));
    expect(updateStandingWatch).not.toHaveBeenCalled();
    fireEvent.input(zone, { target: { value: "UTC" } });
    flush();
    fireEvent.submit(form);
    await waitFor(() => expect(updateStandingWatch).toHaveBeenCalledTimes(1));
    await screen.findByTestId("standing-watch-editor-error");
    expect(saved).not.toHaveBeenCalled();
    expect(Number(cents.value)).toBe(0.1);
    expect(cap.value).toBe("3");
    fireEvent.submit(form);
    fireEvent.submit(form);
    await waitFor(() => expect(saved).toHaveBeenCalledWith(updated));
    expect(updateStandingWatch).toHaveBeenCalledTimes(2);
    expect(updateStandingWatch).toHaveBeenLastCalledWith(PROJ_ID, existing.watch_id, {
      revision: 13, daily_run_cap: 3, run_spend_limit_nano_usd: 100_000_000,
    });
  });

  it("uses settled project folders for proposals and lets a timer move to an existing chat without a root", async () => {
    const watch = makeAgentWatch({ standing_draft: { name: "Review", prompt: "Review changes" } });
    const existing = makeStandingWatch({ model_id: "" });
    const updateStandingWatch = vi.fn(async () => ({ ...existing, revision: 2,
      target: { kind: "existing_chat", session_id: SESS_ID } }));
    const client = stubClient({
      listWatches: async () => ({ watches: [watch] }),
      getProjectWatchSnapshot: async () => ({
        watches: [{ watch_id: existing.watch_id, owner_kind: "person", project_id: PROJ_ID,
          revision: existing.revision, standing_watch: existing }],
        sequence: 1, runs: [], enabled_standing_total: 1,
        daily_spend_cap_nano_usd: 16_000_000_000, has_unpriced_standing_watch: false,
      }),
      listWorkflows: async () => [], updateStandingWatch,
    });
    const projects = createProjectsStore(() => client, { onProjectEvent: () => () => undefined });
    await refreshSessionWatches(client, SESS_ID);
    await refreshProjectWatches(client, PROJ_ID);
    const saved = vi.fn();
    render(() => {
      const primary = createPrimaryRootLookup(projects);
      const slot = createWatchProposalSlot({ client: () => client, projectId: () => PROJ_ID,
        sessionId: () => SESS_ID, announceLive: () => false });
      return <PrimaryRootContext value={primary}>
        {slot.children()}
        <StandingWatchEditor projectId={PROJ_ID} seed={seedFromExistingStandingWatch(existing)}
          existingWatch={existing} client={() => client} canSave onSaved={saved} onCancel={vi.fn()}
          onDiscard={vi.fn()} onReload={vi.fn()} />
      </PrimaryRootContext>;
    });
    const project = { id: PROJ_ID, name: "Notes", roots: [], outside_root_id: "", roots_generation: 1,
      session_count: 1, starred: false, is_draft: false, promotion: null,
      last_opened_at: watch.created_at, created_at: watch.created_at };
    await screen.findByTestId("watch-proposal-keep-watch-1");
    projects.load([project]);
    await screen.findByTestId("watch-proposal-review-watch-1");
    const form = screen.getByTestId("standing-watch-editor");
    fireEvent.submit(form);
    const target = screen.getByLabelText("Target");
    await waitFor(() => expect(document.activeElement).toBe(target));
    expect(updateStandingWatch).not.toHaveBeenCalled();
    expect(target.getAttribute("aria-describedby")).toBe(screen.getByTestId("standing-watch-editor-error").id);
    fireEvent.click(target);
    flush();
    fireEvent.click(screen.getByRole("option", { name: "Existing chat" }));
    flush();
    fireEvent.input(screen.getByLabelText("Session ID"), { target: { value: SESS_ID } });
    flush();
    fireEvent.submit(form);
    await waitFor(() => expect(saved).toHaveBeenCalledOnce());
    expect(updateStandingWatch).toHaveBeenCalledWith(PROJ_ID, existing.watch_id, {
      revision: existing.revision, target: { kind: "existing_chat", session_id: SESS_ID },
    });
    projects.upsert({ ...project, roots: [{ id: "attached", is_primary: true, path: "/notes", label: "Notes",
      added_at: watch.created_at, kind: "attached" }] });
    await screen.findByTestId("watch-proposal-keep-watch-1");
  });

  it("blocks a detached gate without remapping it, then clears it explicitly", async () => {
    const gate = { kind: "file_change" as const, root_id: "b", path: "src", glob: "*.ts" };
    const existing = makeStandingWatch({ gate, allow_unpriced: true, revision: 7 });
    const a = { id: "a", label: "App", path: "/app" };
    const b = { id: "b", label: "Lib", path: "/lib" };
    let roots = [a, b];
    const getProject = vi.fn(async () => ({ id: PROJ_ID, roots }));
    const updateStandingWatch = vi.fn(async () => makeStandingWatch({ revision: 8, model_id: "" }));
    const { form, saved } = editWatch(existing, stubClient({ getProject, updateStandingWatch, listWorkflows: async () => [] }));
    const folder = screen.getByLabelText("Gate folder");
    await waitFor(() => expect(folder.textContent).toContain("/lib"));
    fireEvent.input(screen.getByLabelText("Gate glob"), { target: { value: "**/*.tsx" } });
    flush();
    roots = [a];
    fireEvent.submit(form);
    await screen.findByTestId("standing-watch-editor-error");
    expect(updateStandingWatch).not.toHaveBeenCalled();
    expect(getProject).toHaveBeenCalledTimes(2);
    expect(folder.textContent).not.toContain("/app");
    expect(screen.getByLabelText<HTMLInputElement>("Gate glob").value).toBe("**/*.tsx");
    fireEvent.click(screen.getByLabelText("Gate"));
    flush();
    fireEvent.click(screen.getByRole("option", { name: "No gate" }));
    flush();
    fireEvent.click(screen.getByLabelText(/Allow unpriced models/));
    fireEvent.input(screen.getByLabelText("Model (optional)"), { target: { value: "" } });
    flush();
    fireEvent.submit(form);
    await waitFor(() => expect(saved).toHaveBeenCalledOnce());
    expect(updateStandingWatch).toHaveBeenCalledWith(PROJ_ID, existing.watch_id, {
      revision: 7, clear_gate: true, allow_unpriced: false, model_id: "",
    });
  });

  it("preserves the later fold instant on sibling edits and requires review for mixed zones", async () => {
    const now = Date.parse("2027-11-07T09:28:35Z");
    const source = makeAgentWatch({
      repeat: false, created_at: new Date(now).toISOString(),
      expires_at: new Date(Date.now() + 86400000).toISOString(),
      standing_draft: { name: "Review", prompt: "Prepare a report" },
      conditions: [
        { kind: "timer", time_zone: "America/Los_Angeles", delay_ms: 60000 },
        { kind: "timer", time_zone: "Europe/London", every_minutes: 30 },
      ],
    });
    const seed = buildEditorSeedFromAgentWatch(source, undefined, now);
    expect(seed.timeZone).toBe("");
    expect(seed.conditions[0]?.at).toBe("2027-11-07T09:30:00Z");
    const draft = draftFromSeed(seed);
    draft.timeZone = "America/Los_Angeles";
    draft.conditions[1]!.every_minutes = "45";
    expect(normalizeDraft(draft, [], ["default"], true, now)).toMatchObject({
      conditions: [{ at: "2027-11-07T09:30:00Z" }, { every_minutes: 45 }],
    });
    const keepWatch = vi.fn();
    const client = stubClient({ keepWatch, listWatches: async () => ({ watches: [source] }),
      getProjectWatchSnapshot: async () => ({ watches: [] }) });
    await refreshSessionWatches(client, SESS_ID);
    const opened = vi.fn();
    const unregister = registerOpenRunningStageSink(opened);
    render(() => createWatchProposalSlot({ client: () => client, projectId: () => PROJ_ID,
      sessionId: () => SESS_ID, announceLive: () => false }).children());
    expect(screen.queryByTestId("watch-proposal-keep-watch-1")).toBeNull();
    fireEvent.click(screen.getByTestId("watch-proposal-review-watch-1"));
    expect(opened).toHaveBeenCalledWith(expect.objectContaining({
      prefillFromWatch: expect.objectContaining({ handle: source.handle, reviewChanges: true }),
    }));
    expect(keepWatch).not.toHaveBeenCalled();
    unregister();
  });

  it("requires disabled replacement ownership and keeps the reviewed revision and explicit clears", async () => {
    const existing = makeStandingWatch({
      state: "disabled", revision: 12, min_gap_minutes: 25, daily_run_cap: 3, allow_unpriced: true,
      run_spend_limit_nano_usd: 1_230_000_000, target: { kind: "existing_chat", session_id: SESS_ID },
      gate: { kind: "git_ref", root_id: "app", ref: "refs/heads/main" },
    });
    const watch = makeAgentWatch({ standing_draft: {
      replaces: existing.watch_id, name: "Updated name", prompt: "Watch this",
    } });
    const updated = makeStandingWatch({ revision: 13, state: "enabled", gate: undefined });
    const keepWatch = vi.fn(async () => ({
      standing_watch: updated,
      receipt: { handle: watch.handle, state: "terminal" as const, terminal_outcome: "kept" as const },
    }));
    const client = stubClient({
      keepWatch, listWorkflows: async () => [],
      getProject: async () => ({ id: PROJ_ID, roots: [{ id: "app", label: "App", path: "/app" }] }),
    });
    upsertStandingWatchInStore(existing);
    upsertAgentWatchInStore(watch);
    const saved = vi.fn();
    const seed = buildEditorSeedFromAgentWatch(watch, existing, Date.now());
    render(() => <StandingWatchEditor projectId={PROJ_ID} seed={seed} existingWatch={existing}
      client={() => client} canSave onSaved={saved} onCancel={vi.fn()} onDiscard={vi.fn()} onReload={vi.fn()} />);
    const form = screen.getByTestId("standing-watch-editor");
    await waitFor(() => expect(screen.getByLabelText("Gate folder").textContent).toContain("/app"));
    fireEvent.click(screen.getByLabelText("Gate"));
    flush();
    fireEvent.click(screen.getByRole("option", { name: "No gate" }));
    fireEvent.input(screen.getByTestId("standing-watch-prompt-input"), { target: { value: "Changed prompt" } });
    fireEvent.click(screen.getByLabelText(/Allow unpriced models/));
    flush();
    fireEvent.submit(form);
    const takeover = screen.getByTestId("standing-watch-enable-takeover");
    await waitFor(() => expect(document.activeElement).toBe(takeover));
    expect(keepWatch).not.toHaveBeenCalled();
    fireEvent.click(takeover);
    upsertStandingWatchInStore({ ...existing, revision: 13 });
    flush();
    fireEvent.submit(form);
    fireEvent.submit(form);
    await waitFor(() => expect(saved).toHaveBeenCalledWith(updated));
    expect(keepWatch).toHaveBeenCalledOnce();
    expect(keepWatch).toHaveBeenCalledWith(SESS_ID, watch.handle, {
      revision: 12, enable: true, clear_gate: true, prompt: "Changed prompt", allow_unpriced: false,
      min_gap_minutes: 25, daily_run_cap: 3, run_spend_limit_nano_usd: 1_230_000_000,
      target: existing.target, workflow_id: "default", time_zone: "UTC",
    });
  });

  it("defaults disabled plain Edit checkbox unchecked, omits state on ordinary save, and preserves deliberate opt-in across rerenders", async () => {
    const existing = makeStandingWatch({
      state: "disabled", revision: 7, name: "Nightly check", prompt: "Summarize failures",
    });
    const renamed = makeStandingWatch({
      ...existing, revision: 8, name: "Nightly check renamed", state: "disabled",
    });
    const enabled = makeStandingWatch({
      ...existing, revision: 9, name: "Nightly check enabled", state: "enabled",
    });
    const updateStandingWatch = vi.fn()
      .mockResolvedValueOnce(renamed)
      .mockResolvedValueOnce(enabled);
    const client = stubClient({
      updateStandingWatch,
      listWorkflows: async () => ["default"],
      getProject: async () => ({ id: PROJ_ID, roots: [{ id: "app", label: "App", path: "/app" }] }),
    });
    upsertStandingWatchInStore(existing);

    // 1. Plain Edit starts unchecked; ordinary rename Save must NOT send state: "enabled".
    const saved1 = vi.fn();
    const seed1 = seedFromExistingStandingWatch(existing);
    const first = render(() => (
      <StandingWatchEditor projectId={PROJ_ID} seed={seed1} existingWatch={existing}
        client={() => client} canSave onSaved={saved1} onCancel={vi.fn()} onDiscard={vi.fn()} onReload={vi.fn()} />
    ));
    const checkbox1 = screen.getByTestId("standing-watch-enable-takeover") as HTMLInputElement;
    expect(checkbox1.checked).toBe(false);
    fireEvent.input(screen.getByTestId("standing-watch-name-input"), { target: { value: "Nightly check renamed" } });
    flush();
    fireEvent.submit(screen.getByTestId("standing-watch-editor"));
    await waitFor(() => expect(saved1).toHaveBeenCalledWith(renamed));
    expect(updateStandingWatch).toHaveBeenNthCalledWith(1, PROJ_ID, existing.watch_id, {
      revision: 7,
      name: "Nightly check renamed",
    });
    first.unmount();

    // 2. Deliberate opt-in persists through reactive store updates and field edits, sending state: "enabled".
    upsertStandingWatchInStore(renamed);
    const saved2 = vi.fn();
    const seed2 = seedFromExistingStandingWatch(renamed);
    render(() => (
      <StandingWatchEditor projectId={PROJ_ID} seed={seed2} existingWatch={renamed}
        client={() => client} canSave onSaved={saved2} onCancel={vi.fn()} onDiscard={vi.fn()} onReload={vi.fn()} />
    ));
    const checkbox2 = screen.getByTestId("standing-watch-enable-takeover") as HTMLInputElement;
    expect(checkbox2.checked).toBe(false);
    fireEvent.click(checkbox2);
    expect(checkbox2.checked).toBe(true);
    // Trigger store update and another input edit; explicit consent must stay checked.
    upsertStandingWatchInStore({ ...renamed, name: "Nightly check renamed" });
    fireEvent.input(screen.getByTestId("standing-watch-name-input"), { target: { value: "Nightly check enabled" } });
    flush();
    expect((screen.getByTestId("standing-watch-enable-takeover") as HTMLInputElement).checked).toBe(true);
    fireEvent.submit(screen.getByTestId("standing-watch-editor"));
    await waitFor(() => expect(saved2).toHaveBeenCalledWith(enabled));
    expect(updateStandingWatch).toHaveBeenNthCalledWith(2, PROJ_ID, renamed.watch_id, {
      revision: 8,
      name: "Nightly check enabled",
      state: "enabled",
    });
  });

  it("stacks 4 proposals (2 oldest + overflow card) alongside an active session slot, supports Hide watermark reset, conflict Review changes, Keep, Edit and keep, and Dismiss", async () => {
    const p1 = makeAgentWatch({
      watch_id: "00000000-0000-4000-8000-000000000101",
      handle: "watch-1",
      created_at: "2026-04-20T10:01:00Z",
      standing_draft: {
        name: "First check",
        prompt: "Check main CI",
      },
    });
    const p2 = makeAgentWatch({
      watch_id: "00000000-0000-4000-8000-000000000102",
      handle: "watch-2",
      created_at: "2026-04-20T10:02:00Z",
      conditions: [{ kind: "timer", every_minutes: 10_080 }],
      standing_draft: {
        name: "Weekly audit",
        prompt: "Audit dependencies",
        replaces: "00000000-0000-4000-8000-000000000201",
      },
    });
    const p3 = makeAgentWatch({
      watch_id: "00000000-0000-4000-8000-000000000103",
      handle: "watch-3",
      created_at: "2026-04-20T10:03:00Z",
      standing_draft: { name: "Third check", prompt: "Check staging" },
    });
    const p4 = makeAgentWatch({
      watch_id: "00000000-0000-4000-8000-000000000104",
      handle: "watch-4",
      created_at: "2026-04-20T10:04:00Z",
      standing_draft: { name: "Fourth check", prompt: "Check canary" },
    });

    const existing = makeStandingWatch({ revision: 2 });
    await refreshProjectWatches(
      stubClient({
        getProjectWatchSnapshot: vi.fn(async () => ({
          watches: [
            {
              watch_id: existing.watch_id,
              owner_kind: "person" as const,
              project_id: PROJ_ID,
              revision: 2,
              standing_watch: existing,
            },
          ],
          daily_spend_cap_nano_usd: 16_000_000_000,
          has_unpriced_standing_watch: false,
          sequence: 1, runs: [], enabled_standing_total: 1,
        })),
      }),
      PROJ_ID,
    );
    await refreshSessionWatches(
      stubClient({
        listWatches: vi.fn(async () => ({ watches: [p1, p2, p3, p4] })),
      }),
      SESS_ID,
    );

    let keepAttempt = 0;
    const keepWatch = vi.fn(async (_sid: string, handle: string) => {
      keepAttempt += 1;
      if (handle === "watch-2" && keepAttempt === 1) {
        throw new LycaonApiError(
          "Watch changed since loaded.",
          409,
          "watch_revision_conflict",
          { title: "Watch changed" },
        );
      }
      return {
        standing_watch: makeStandingWatch({
          watch_id: "00000000-0000-4000-8000-000000000299",
          name: "First check",
        }),
        receipt: { handle, state: "terminal" as const, terminal_outcome: "kept" as const },
      };
    });
    const cancelWatch = vi.fn(async (_sid: string, handle: string) => {
      const base = sessionWatchesFor(SESS_ID).byHandle.get(handle) ?? p1;
      return {
        watch: {
          ...base,
          state: "terminal" as const,
          terminal_outcome: "dismissed" as const,
          revision: 5,
        },
        receipt: { handle, state: "terminal" as const, terminal_outcome: "dismissed" as const },
      };
    });

    const client = stubClient({
      keepWatch,
      cancelWatch,
      listWatches: vi.fn(async () => ({ watches: [p1, p2, p3, p4] })),
      getProjectWatchSnapshot: vi.fn(async () => ({
        watches: [],
        daily_spend_cap_nano_usd: 0,
        has_unpriced_standing_watch: false,
        sequence: 1, runs: [], enabled_standing_total: 0,
      })),
    });

    const openedRequests: unknown[] = [];
    registerOpenRunningStageSink((req) => openedRequests.push(req));

    render(() => {
      const proposal = createWatchProposalSlot({
        sessionId: () => SESS_ID,
        projectId: () => PROJ_ID,
        client: () => client,
        announceLive: () => true,
      });
      return (
        <div>
          <div data-testid="pending-approval-banner">Approval waiting</div>
          <ChatTopChromeStack
            notifications={{
              present: () => true,
              children: () => <div>Shared notices</div>,
            }}
            proposal={proposal}
            verify={{
              present: () => true,
              children: () => <div>Verify suggestion</div>,
            }}
          />
        </div>
      );
    });

    // Pending approval coexists unaffected; two oldest proposal cards + overflow card render.
    expect(screen.getByTestId("pending-approval-banner")).toBeTruthy();
    expect(screen.getByTestId("watch-proposal-card-watch-1")).toBeTruthy();
    expect(screen.getByTestId("watch-proposal-card-watch-2")).toBeTruthy();
    expect(screen.queryByTestId("watch-proposal-card-watch-3")).toBeNull();
    expect(screen.getByTestId("watch-proposal-overflow-card").textContent).toContain(
      "2 more proposals",
    );

    // Largest-unit wording on cards 1 & 2.
    expect(screen.getByTestId("watch-proposal-when-watch-1").textContent).toContain(
      "Every 90 minutes · New chat each run · Estimated limit $16 a day",
    );
    expect(screen.getByTestId("watch-proposal-when-watch-2").textContent).toContain(
      "Every week · New chat each run · Estimated limit $16 a day",
    );

    // Hide overflow card -> hides only overflow card, proposals stay in store.
    const hideBtn = screen.getByTestId("watch-proposal-overflow-hide");
    expect(hideBtn.getAttribute("aria-label")).toBe("Hide");
    hideBtn.focus();
    flush(() => fireEvent.click(hideBtn));
    expect(screen.queryByTestId("watch-proposal-overflow-card")).toBeNull();
    expect(sessionWatchesFor(SESS_ID).proposals.length).toBe(4);

    // Arrival of a 5th proposal resets overflow hide automatically.
    const p5 = makeAgentWatch({
      watch_id: "00000000-0000-4000-8000-000000000105",
      handle: "watch-5",
      created_at: "2026-04-20T10:05:00Z",
      standing_draft: { name: "Fifth check", prompt: "Check prod" },
    });
    flush(() => upsertAgentWatchInStore(p5));
    expect(screen.getByTestId("watch-proposal-overflow-card").textContent).toContain(
      "3 more proposals",
    );

    // Revision conflict on watch-2 Keep switches line 3 and turns primary action into Review changes.
    fireEvent.click(screen.getByTestId("watch-proposal-keep-watch-2"));
    await waitFor(() => {
      expect(
        screen.getByTestId("watch-proposal-conflict-watch-2").textContent,
      ).toBe("This watch changed since the proposal");
    });
    expect(keepWatch).toHaveBeenCalledWith(SESS_ID, "watch-2", {
      revision: 2, target: { kind: "new_chat" }, workflow_id: "default", model_id: "mock:fast",
      min_gap_minutes: 15, run_spend_limit_nano_usd: 2_000_000_000, daily_run_cap: 8,
      allow_unpriced: false, time_zone: "UTC",
    });
    const reviewBtn = screen.getByTestId("watch-proposal-review-watch-2");
    expect(reviewBtn.textContent).toBe("Review changes");
    fireEvent.click(reviewBtn);
    expect(openedRequests[openedRequests.length - 1]).toMatchObject({
      projectId: PROJ_ID,
      prefillFromWatch: { sessionId: SESS_ID, handle: "watch-2", reviewChanges: true },
    });

    // Keep watch-1 settles card; Dismiss watch-2 cancels it.
    fireEvent.click(screen.getByTestId("watch-proposal-keep-watch-1"));
    await waitFor(() => {
      expect(screen.queryByTestId("watch-proposal-card-watch-1")).toBeNull();
    });
    expect(keepWatch).toHaveBeenCalledWith(SESS_ID, "watch-1", {
      target: { kind: "new_chat" }, workflow_id: "default", model_id: "",
      min_gap_minutes: 15, run_spend_limit_nano_usd: 2_000_000_000, daily_run_cap: 8,
      allow_unpriced: false, time_zone: viewerTimeZone(),
    });
    const dismissBtn = screen.getByTestId("watch-proposal-dismiss-watch-2");
    expect(dismissBtn.getAttribute("aria-label")).toBe("Dismiss proposal");
    fireEvent.click(dismissBtn);
    await waitFor(() => {
      expect(screen.queryByTestId("watch-proposal-card-watch-2")).toBeNull();
    });
  });

  it("keeps collapsed transcript rows clean and exposes delivery, Cancel watch, Keep, and final receipt recovery inside expanded details alongside distinct Stop command", async () => {
    const derived = makeAgentWatch({
      handle: "watch-7",
      derived: true,
      keepable: false,
      repeat: false,
      source_process_id: "cmd-1",
      conditions: [{ kind: "process_done", process_id: "cmd-1" }],
      condition_summary: "When command cmd-1 finishes",
    });
    await refreshSessionWatches(
      stubClient({ listWatches: vi.fn(async () => ({ watches: [derived] })) }),
      SESS_ID,
    );

    const updateWatchDelivery = vi.fn(async () => ({
      ...derived,
      delivery: "wake" as const,
      revision: 2,
    }));
    const cancelWatch = vi.fn(async () => ({
      watch: {
        ...derived,
        state: "terminal" as const,
        terminal_outcome: "canceled" as const,
        revision: 3,
      },
      receipt: {
        handle: "watch-7",
        state: "terminal" as const,
        terminal_outcome: "canceled" as const,
      },
    }));
    const getWatch = vi.fn(async () => ({
      ...derived,
      state: "terminal" as const,
      terminal_outcome: "canceled" as const,
      final_receipt: {
        handle: "watch-7",
        state: "terminal" as const,
        terminal_outcome: "canceled" as const,
        standing_watch_id: "00000000-0000-4000-8000-000000000777",
      },
      revision: 4,
    }));

    const client = stubClient({
      listWatches: vi.fn(async () => ({ watches: [derived] })),
      updateWatchDelivery,
      cancelWatch,
      getWatch,
      getSessionBackgroundProcessOutput: vi.fn(async () => ({
        process_id: "cmd-1",
        chunks: [],
        truncated: false,
        running: true,
      })),
    });

    const cmdPart: ToolPartView = {
      id: "m1:tc1",
      toolCallId: "tc1",
      assistantMessageId: "m1",
      messageId: "m2",
      tool: "command",
      kind: "command",
      status: "running",
      process: { handle: "cmd-1", running: true },
      output: JSON.stringify({ derived_watches: [{ handle: "watch-7" }] }),
    };
    const descriptor: ActionDescriptor = {
      label: "Run command",
      status: "running",
      ran: { noun: "command", text: "{ npm run build; } &" },
      row: [],
      facts: [],
      links: [],
    };

    render(() => (
      <ActionCard
        part={cmdPart}
        action={descriptor}
        sessionId={SESS_ID}
        projectId={PROJ_ID}
        client={client}
      />
    ));

    // Collapsed row has zero watch controls in Tab order (A7).
    expect(screen.queryByTestId("action-watch-controls")).toBeNull();
    expect(screen.queryByTestId("action-watch-cancel-watch-7")).toBeNull();

    // Expand tool row by keyboard/click -> exposes Stop command AND distinct Cancel watch.
    const disclosure = screen.getByRole("button");
    disclosure.focus();
    fireEvent.click(disclosure);
    flush();

    expect(screen.getByTestId("background-process-stop").textContent).toBe("Stop");
    expect(screen.getByTestId("action-watch-cancel-watch-7").textContent).toBe(
      "Cancel watch",
    );
    // A watch the host derived from a command cannot be kept.
    expect(screen.queryByTestId("action-watch-keep-watch-7")).toBeNull();

    // Switch delivery to wake, then cancel watch, reconnect, and inspect to recover final receipt.
    fireEvent.click(screen.getByTestId("action-watch-delivery-watch-7"));
    flush();
    await waitFor(() => {
      expect(screen.getByTestId("action-watch-state-watch-7").textContent).toContain(
        "Live (wake)",
      );
    });
    expect(updateWatchDelivery).toHaveBeenCalledExactlyOnceWith(SESS_ID, "watch-7", { delivery: "wake" });

    fireEvent.click(screen.getByTestId("action-watch-cancel-watch-7"));
    flush();
    await waitFor(() => {
      expect(screen.getByTestId("action-watch-receipt-watch-7").textContent).toContain(
        "canceled",
      );
    });
    expect(cancelWatch).toHaveBeenCalledExactlyOnceWith(SESS_ID, "watch-7");

    invalidateWatchesForReconnect();
    expect(sessionWatchesFor(SESS_ID).hydrated).toBe(false);
    expect(getWatch).not.toHaveBeenCalled();
    expect(screen.getByTestId("action-watch-receipt-watch-7").textContent).not.toContain(
      "00000000-0000-4000-8000-000000000777",
    );
    fireEvent.click(screen.getByTestId("action-watch-inspect-watch-7"));
    flush();
    await waitFor(() => {
      expect(getWatch).toHaveBeenCalledWith(SESS_ID, "watch-7");
      expect(screen.getByTestId("action-watch-receipt-watch-7").textContent).toContain(
        "00000000-0000-4000-8000-000000000777",
      );
    });
    expect(sessionWatchesFor(SESS_ID).byHandle.get("watch-7")?.revision).toBe(4);
  });

  it("opens Keep from an expanded watch row for the watch that row created", async () => {
    const watches = [
      makeAgentWatch({ handle: "watch-1" }),
      makeAgentWatch({ watch_id: "00000000-0000-4000-8000-000000000102", handle: "watch-2" }),
    ];
    const client = stubClient({ listWatches: vi.fn(async () => ({ watches })) });
    await refreshSessionWatches(client, SESS_ID);
    const opened = vi.fn();
    registerOpenRunningStageSink(opened);
    const part: ToolPartView = {
      id: "m1:tc2", toolCallId: "tc2", assistantMessageId: "m1", messageId: "m2",
      tool: "watch", kind: "generic", status: "completed",
      output: JSON.stringify({ handle: "watch-2" }),
    };
    const descriptor: ActionDescriptor = {
      label: "Watch", status: "done", ran: { noun: "target", text: "Every 90 minutes" }, row: [], facts: [], links: [],
    };
    render(() => <ActionCard part={part} action={descriptor} sessionId={SESS_ID} projectId={PROJ_ID} client={client} />);
    fireEvent.click(screen.getByRole("button"));
    flush();

    expect(screen.queryByTestId("action-watch-item-watch-1")).toBeNull();
    fireEvent.click(screen.getByTestId("action-watch-keep-watch-2"));
    expect(opened).toHaveBeenCalledExactlyOnceWith({
      projectId: PROJ_ID,
      prefillFromWatch: { sessionId: SESS_ID, handle: "watch-2" },
    });
  });

  it("supports standing watch CRUD, queued runs, run history, chat header link, project notices, and cross-view settlement", async () => {
    const appStore = createAppStore();
    appStore.actions.setSidecarStatus("connected");
    const noticeStore = createNoticeStore();
    const stopNotices = mountStandingWatchNotices({ notices: noticeStore });

    applyProjectBackgroundSnapshot(PROJ_ID, { revision: 1, processes: [] });
    await refreshProjectWatches(
      stubClient({
        getProjectWatchSnapshot: vi.fn(async () => ({
          watches: [],
          daily_spend_cap_nano_usd: 0,
          has_unpriced_standing_watch: false,
          sequence: 1, runs: [], enabled_standing_total: 0,
        })),
      }),
      PROJ_ID,
    );

    let currentStanding = makeStandingWatch();
    const queuedRun: WatchRun = {
      sequence: 1, watch_state: currentStanding.state,
      run_id: "00000000-0000-4000-8000-000000000301",
      watch_id: currentStanding.watch_id,
      watch_name: currentStanding.name,
      project_id: PROJ_ID,
      status: "queued",
      scheduled_at: "2026-04-20T12:00:00Z",
      missed_count: 2,
      spend_limit_nano_usd: 2_000_000_000,
      allow_unpriced: false,
      created_at: "2026-04-20T12:00:00Z",
    };
    const completedRun: WatchRun = {
      ...queuedRun,
      run_id: "00000000-0000-4000-8000-000000000302",
      status: "completed",
      session_id: SESS_ID,
      ended_at: new Date().toISOString(),
    };

    const createStandingWatch = vi.fn(async (_pid, req) => {
      currentStanding = makeStandingWatch({
        name: req.name,
        prompt: req.prompt,
        conditions: req.conditions,
        time_zone: req.time_zone ?? "UTC",
        recent_runs: [queuedRun, completedRun],
      });
      return currentStanding;
    });
    const pauseStandingWatch = vi.fn(async () => {
      currentStanding = {
        ...currentStanding,
        state: "paused",
        state_reason: "consecutive_failures",
        revision: currentStanding.revision + 1,
      };
      return currentStanding;
    });
    const runStandingWatchNow = vi.fn(async () => queuedRun);
    const deleteStandingWatch = vi.fn(async () => undefined);
    const listWatchRuns = vi.fn(async () => ({ runs: [completedRun] }));

    const client = stubClient({
      createStandingWatch,
      pauseStandingWatch,
      runStandingWatchNow,
      deleteStandingWatch,
      listWatchRuns,
      getProjectWatchSnapshot: vi.fn(async () => ({
        watches: [
          {
            watch_id: currentStanding.watch_id,
            owner_kind: "person" as const,
            project_id: PROJ_ID,
            revision: currentStanding.revision,
            standing_watch: currentStanding,
          },
        ],
        daily_spend_cap_nano_usd: 16_000_000_000,
        has_unpriced_standing_watch: false,
        sequence: 1, runs: [], enabled_standing_total: 1,
      })),
    });

    appStore.actions.setCurrentSession({
      id: SESS_ID,
      root_session_id: SESS_ID,
      project_id: PROJ_ID,
      owner_person_id: OWNER_ID,
      mode: "agent",
      started: true,
      status: "idle",
      posture: "build",
      activity_at: "2026-04-20T12:00:00Z",
      created_at: "2026-04-20T12:00:00Z",
      updated_at: "2026-04-20T12:00:00Z",
      ui: {
        standing_watch: {
          watch_id: currentStanding.watch_id,
          watch_name: "Nightly suite",
          run_id: completedRun.run_id,
          deleted: false,
        },
      },
    });

    const onOpenSession = vi.fn();
    render(() => (
      <div style={{ width: "360px" }}>
        <ProjectContextZone
          projectId={PROJ_ID}
          onOpenStage={() => undefined}
          isStageActive={(id) => id === "running"}
          isStageAvailable={() => true}
        />
        <ChatTabChromeProvider sessionKey={SESS_ID}>
          <ChatTabRail
            appStore={appStore}
            sessionId={SESS_ID}
            onOpenWorker={() => undefined}
            worklogOpen={false}
            onOpenWorklog={() => undefined}
          />
        </ChatTabChromeProvider>
        <ProjectRunningView
          projectId={PROJ_ID}
          appStore={appStore}
          client={client}
          onOpenSession={onOpenSession}
        />
      </div>
    ));

    // Empty state offers New standing watch.
    expect(screen.getByTestId("project-running-empty").textContent).toBe(
      "Nothing running or watching",
    );
    fireEvent.click(screen.getByTestId("activity-new-standing-watch"));
    flush();

    // Fill editor and verify live 3-run preview in time_zone.
    fireEvent.input(screen.getByTestId("standing-watch-name-input"), {
      target: { value: "Nightly suite" },
    });
    flush();
    fireEvent.input(screen.getByTestId("standing-watch-prompt-input"), {
      target: { value: "Run full test suite" },
    });
    flush();
    fireEvent.click(screen.getByTestId("standing-watch-next-runs").querySelector("button")!);
    flush();
    fireEvent.input(screen.getByTestId("standing-watch-timezone-input"), {
      target: { value: "America/New_York" },
    });
    flush();
    expect(screen.getByTestId("standing-watch-next-runs").textContent).toContain(
      "America/New_York",
    );

    const editor = screen.getByTestId("standing-watch-editor");
    fireEvent.submit(editor);
    fireEvent.submit(editor);
    flush();
    expect(createStandingWatch).toHaveBeenCalledTimes(1);
    await waitFor(() => {
      expect(
        screen.getByTestId(`standing-watch-name-${currentStanding.watch_id}`)
          .textContent,
      ).toBe("Nightly suite");
    });

    // Header spend line, queued run in Live, and run history with missed count + Open chat.
    expect(screen.getByTestId("activity-daily-spend-line").textContent).toBe(
      "Estimated limit $16 a day across 1 standing watch",
    );
    expect(
      screen.getByTestId(`activity-queued-run-${queuedRun.run_id}`).textContent,
    ).toContain("Queued · Release check");
    expect(
      screen.getByTestId(`standing-watch-history-missed-${completedRun.run_id}`)
        .textContent,
    ).toBe("Missed 2");
    fireEvent.click(
      screen.getByTestId(`standing-watch-history-chat-${completedRun.run_id}`),
    );
    flush();
    expect(onOpenSession).toHaveBeenCalledWith(SESS_ID);

    // Chat header links to the standing watch while it exists.
    expect(screen.getByTestId("chat-header-standing-watch-link").textContent).toBe(
      "Nightly suite",
    );

    // Pause with consecutive_failures -> raises project notice and attention dot on Activity.
    fireEvent.click(
      screen.getByTestId(`standing-watch-menu-${currentStanding.watch_id}-trigger`),
    );
    flush();
    fireEvent.click(
      screen.getByTestId(`standing-watch-pause-${currentStanding.watch_id}`),
    );
    flush();
    await waitFor(() => {
      expect(screen.getByTestId("project-context-attention-running")).toBeTruthy();
    });
    const scopeKey = noticeScopeKey(projectScope(PROJ_ID));
    expect(
      noticeStore
        .index()
        .get(scopeKey)
        ?.some((n) => n.code === "standing_watch_paused"),
    ).toBe(true);

    // SSE delete settles the list, clears notice and dot, and updates the chat header.
    applyWatchUpdatedEvent({
      sequence: 2,
      action: "deleted",
      watch_id: currentStanding.watch_id,
      owner_kind: "person",
      project_id: PROJ_ID,
      revision: 99,
    });
    await waitFor(() => {
      expect(projectWatchesFor(PROJ_ID).standingWatches.length).toBe(0);
      expect(
        screen.queryByTestId("project-context-attention-running"),
      ).toBeNull();
      expect(
        screen.getByTestId("chat-header-standing-watch-deleted").textContent,
      ).toBe("Deleted standing watch · Nightly suite");
    });
    expect(
      noticeStore
        .index()
        .get(scopeKey)
        ?.some((n) => n.code === "standing_watch_paused") ?? false,
    ).toBe(false);

    openRunningStage({ projectId: PROJ_ID, createNew: true });
    flush();
    expect(screen.getByTestId("standing-watch-editor")).toBeTruthy();

    stopNotices();
  });

  it("covers condition field editors, disabled notices, watch actions, and live section rows", async () => {
    const [conds, setConds] = createSignal<ConditionDraft[]>([
      { id: 0, kind: "timer", every_minutes: "60" },
    ]);
    render(() => (
      <StandingWatchConditionFields
        fields={{
          id: value => value, describedBy: () => undefined, retry: () => undefined,
          folders: [{ id: "app", label: "App", path: "/app" }, { id: "repo", label: "Repo", path: "/repo" }],
        }}
        zone="UTC"
        conditions={conds()}
        highlighted={true}
        onChange={setConds}
      />
    ));

    fireEvent.click(screen.getByTestId("standing-watch-add-condition"));
    flush();
    expect(conds().length).toBe(2);
    expect(conds()[1]?.every_minutes).toBe("");

    // Switch condition 1 timer mode -> calendar -> edit days + times -> at -> edit at -> interval.
    fireEvent.click(screen.getByLabelText("Condition 1 timer mode"));
    flush();
    fireEvent.click(screen.getByRole("option", { name: "Calendar" }));
    flush();
    fireEvent.click(screen.getByLabelText("Condition 1 calendar days"));
    flush();
    fireEvent.click(screen.getByRole("option", { name: "Every day" }));
    flush();
    fireEvent.input(screen.getByLabelText("Condition 1 calendar times"), {
      target: { value: "08:30, 17:30" },
    });
    flush();
    expect(conds()[0]?.calendar).toEqual({
      days: ["every_day"],
      times: "08:30, 17:30",
    });

    fireEvent.click(screen.getByLabelText("Condition 1 timer mode"));
    flush();
    fireEvent.click(screen.getByRole("option", { name: "One-time date" }));
    flush();
    fireEvent.input(screen.getByLabelText("Condition 1 at time"), {
      target: { value: "2027-06-01T10:00" },
    });
    flush();
    expect(conds()[0]?.at).toBe("2027-06-01T10:00");

    // Switch condition 1 kind -> git_ref and edit ref + root; then file_change and edit path + glob.
    fireEvent.click(screen.getByLabelText("Condition 1 kind"));
    flush();
    fireEvent.click(screen.getByRole("option", { name: "Git ref" }));
    flush();
    fireEvent.input(screen.getByLabelText("Condition 1 Git ref"), {
      target: { value: "refs/heads/release" },
    });
    flush();
    fireEvent.click(screen.getByLabelText("Condition 1 folder"));
    flush();
    fireEvent.click(screen.getByRole("option", { name: /Repo/ }));
    flush();
    expect(conds()[0]).toEqual({
      id: 0,
      kind: "git_ref",
      ref: "refs/heads/release",
      root_id: "repo",
    });

    fireEvent.click(screen.getByLabelText("Condition 1 kind"));
    flush();
    fireEvent.click(screen.getByRole("option", { name: "File change" }));
    flush();
    fireEvent.input(screen.getByLabelText("Condition 1 file path"), {
      target: { value: "packages/ui" },
    });
    flush();
    fireEvent.input(screen.getByLabelText("Condition 1 glob"), {
      target: { value: "**/*.tsx" },
    });
    flush();
    expect(conds()[0]).toEqual({
      id: 0,
      kind: "file_change",
      path: "packages/ui",
      glob: "**/*.tsx",
    });

    fireEvent.click(screen.getAllByText("Remove")[0]!);
    flush();
    expect(conds().length).toBe(1);

    // Exercise watch actions + simultaneous paused/disabled standing watch notices and target routing.
    const openedTargets: unknown[] = [];
    const unregisterSink = registerOpenRunningStageSink((target) => {
      openedTargets.push(target);
    });
    const noticeStore = createNoticeStore();
    const pausedFirstSW = makeStandingWatch({
      watch_id: "00000000-0000-4000-8000-000000000311",
      name: "Paused Alpha",
      state: "paused",
      state_reason: "consecutive_failures",
      revision: 2,
    });
    const pausedSecondSW = makeStandingWatch({
      watch_id: "00000000-0000-4000-8000-000000000312",
      name: "Paused Beta",
      state: "paused",
      state_reason: "consecutive_failures",
      revision: 2,
    });
    const disabledSW = makeStandingWatch({
      watch_id: "00000000-0000-4000-8000-000000000313",
      name: "Disabled Gamma",
      state: "disabled",
      state_reason: "owner_access_revoked",
      revision: 3,
    });
    upsertStandingWatchInStore(pausedFirstSW);
    upsertStandingWatchInStore(pausedSecondSW);
    upsertStandingWatchInStore(disabledSW);

    let currentDisabledSW = disabledSW;
    let snapshotRuns: WatchRun[] = [];
    const manualRun: WatchRun = {
      run_id: "00000000-0000-4000-8000-000000000401",
      watch_id: disabledSW.watch_id,
      watch_name: disabledSW.name,
      sequence: 2,
      watch_state: "enabled",
      project_id: PROJ_ID,
      status: "running",
      scheduled_at: "2026-04-20T12:00:00Z",
      missed_count: 0,
      spend_limit_nano_usd: 2_000_000_000,
      allow_unpriced: false,
      created_at: "2026-04-20T12:00:00Z",
    };
    const updateWatchDelivery = vi.fn(async (_sid: string, handle: string, req: { delivery: "collect" | "wake" }) =>
      makeAgentWatch({ handle, delivery: req.delivery, revision: 2 }),
    );
    const updateStandingWatch = vi.fn(async (_pid: string, _wid: string, req: { revision: number; state?: StandingWatch["state"] }) => {
      currentDisabledSW = {
        ...currentDisabledSW,
        state: req.state ?? currentDisabledSW.state,
        state_reason: undefined,
        revision: req.revision + 1,
      };
      return currentDisabledSW;
    });
    const pauseStandingWatch = vi.fn(async (_pid: string, _wid: string, req: { revision: number }) => {
      currentDisabledSW = {
        ...currentDisabledSW,
        state: "paused",
        state_reason: "person",
        revision: req.revision + 1,
      };
      return currentDisabledSW;
    });
    const resumeStandingWatch = vi.fn(async (_pid: string, _wid: string, req: { revision: number }) => {
      currentDisabledSW = {
        ...currentDisabledSW,
        state: "enabled",
        state_reason: undefined,
        revision: req.revision + 1,
      };
      return currentDisabledSW;
    });
    const runStandingWatchNow = vi.fn(async () => {
      snapshotRuns = [manualRun];
      return manualRun;
    });
    const deleteStandingWatch = vi.fn(async () => undefined);
    const getProjectWatchSnapshot = vi.fn(async () => ({
      watches: [pausedFirstSW, pausedSecondSW, currentDisabledSW].map((sw) => ({
        watch_id: sw.watch_id,
        owner_kind: "person" as const,
        project_id: PROJ_ID,
        revision: sw.revision,
        standing_watch: sw,
      })),
      daily_spend_cap_nano_usd: 0,
      has_unpriced_standing_watch: false,
      sequence: snapshotRuns.length > 0 ? 2 : 1,
      runs: snapshotRuns,
      enabled_standing_total: currentDisabledSW.state === "enabled" ? 1 : 0,
    }));

    const actionClient = stubClient({
      getProjectWatchSnapshot,
      updateWatchDelivery,
      updateStandingWatch,
      pauseStandingWatch,
      resumeStandingWatch,
      runStandingWatchNow,
      deleteStandingWatch,
    });

    const stopDisabledNotices = mountStandingWatchNotices({
      notices: noticeStore,
      activeProjectId: () => PROJ_ID,
      getClient: () => actionClient,
    });

    const scopeKey = noticeScopeKey(projectScope(PROJ_ID));
    await waitFor(() => {
      const scoped = noticeStore.index().get(scopeKey);
      expect(scoped?.find((n) => n.code === "standing_watch_paused")).toBeTruthy();
      expect(scoped?.find((n) => n.code === "standing_watch_disabled")).toBeTruthy();
    });
    const scopedInitial = noticeStore.index().get(scopeKey);
    scopedInitial?.find((n) => n.code === "standing_watch_paused")?.interaction?.actions?.[0]?.run?.();
    scopedInitial?.find((n) => n.code === "standing_watch_disabled")?.interaction?.actions?.[0]?.run?.();
    expect(openedTargets).toEqual([
      { projectId: PROJ_ID, watchId: pausedFirstSW.watch_id },
      { projectId: PROJ_ID, watchId: disabledSW.watch_id },
    ]);

    // After the first paused watch resolves, the paused notice retargets to the next paused watch.
    upsertStandingWatchInStore({
      ...pausedFirstSW,
      state: "enabled",
      state_reason: undefined,
      revision: pausedFirstSW.revision + 1,
    });
    await waitFor(() => {
      const nextPaused = noticeStore
        .index()
        .get(scopeKey)
        ?.find((n) => n.code === "standing_watch_paused");
      expect(nextPaused?.message).toContain(pausedSecondSW.name);
    });
    noticeStore
      .index()
      .get(scopeKey)
      ?.find((n) => n.code === "standing_watch_paused")
      ?.interaction?.actions?.[0]?.run?.();
    expect(openedTargets[2]).toEqual({
      projectId: PROJ_ID,
      watchId: pausedSecondSW.watch_id,
    });

    const updatedDelivery = await setSessionWatchDeliveryAction(actionClient, SESS_ID, "watch-9", "wake");
    expect(updateWatchDelivery).toHaveBeenCalledWith(SESS_ID, "watch-9", { delivery: "wake" });
    expect(updatedDelivery).toMatchObject({ handle: "watch-9", delivery: "wake", revision: 2 });
    expect(sessionWatchesFor(SESS_ID).byHandle.get("watch-9")).toMatchObject({
      delivery: "wake",
      revision: 2,
    });

    const enabledWatch = await updateProjectStandingWatchAction(
      actionClient,
      PROJ_ID,
      disabledSW.watch_id,
      { revision: 3, state: "enabled" },
    );
    expect(updateStandingWatch).toHaveBeenCalledWith(PROJ_ID, disabledSW.watch_id, {
      revision: 3,
      state: "enabled",
    });
    expect(enabledWatch).toMatchObject({ state: "enabled", revision: 4 });
    expect(projectWatchesFor(PROJ_ID).standingById.get(disabledSW.watch_id)).toMatchObject({
      state: "enabled",
      revision: 4,
    });

    const pausedWatch = await pauseProjectStandingWatchAction(
      actionClient,
      PROJ_ID,
      disabledSW.watch_id,
      4,
    );
    expect(pauseStandingWatch).toHaveBeenCalledWith(PROJ_ID, disabledSW.watch_id, { revision: 4 });
    expect(pausedWatch).toMatchObject({ state: "paused", revision: 5 });
    expect(projectWatchesFor(PROJ_ID).standingById.get(disabledSW.watch_id)).toMatchObject({
      state: "paused",
      revision: 5,
    });

    const resumedWatch = await resumeProjectStandingWatchAction(
      actionClient,
      PROJ_ID,
      disabledSW.watch_id,
      5,
    );
    expect(resumeStandingWatch).toHaveBeenCalledWith(PROJ_ID, disabledSW.watch_id, { revision: 5 });
    expect(resumedWatch).toMatchObject({ state: "enabled", revision: 6 });
    expect(projectWatchesFor(PROJ_ID).standingById.get(disabledSW.watch_id)).toMatchObject({
      state: "enabled",
      revision: 6,
    });

    const startedRun = await runProjectStandingWatchNowAction(
      actionClient,
      PROJ_ID,
      disabledSW.watch_id,
      6,
    );
    expect(runStandingWatchNow).toHaveBeenCalledWith(PROJ_ID, disabledSW.watch_id, { revision: 6 });
    expect(startedRun).toEqual(manualRun);
    await waitFor(() => {
      expect(projectWatchesFor(PROJ_ID).outstandingRuns.some((r) => r.run_id === manualRun.run_id)).toBe(true);
    });

    await deleteProjectStandingWatchAction(
      actionClient,
      PROJ_ID,
      disabledSW.watch_id,
      6,
    );
    expect(deleteStandingWatch).toHaveBeenCalledWith(PROJ_ID, disabledSW.watch_id, 6);
    expect(projectWatchesFor(PROJ_ID).standingById.get(disabledSW.watch_id)).toBeUndefined();

    stopDisabledNotices();
    unregisterSink();

    // Exercise ActivityLiveSection directly with background processes, derived watches, active runs, and actions.
    const liveStanding = makeStandingWatch({ name: "Deploy check", revision: 2 });
    const queuedStanding = makeStandingWatch({
      watch_id: "00000000-0000-4000-8000-000000000202",
      name: "Nightly audit",
      revision: 2,
    });
    const activeRun: WatchRun = {
      sequence: 1, watch_state: liveStanding.state,
      run_id: "00000000-0000-4000-8000-000000000501",
      watch_id: liveStanding.watch_id,
      watch_name: liveStanding.name,
      project_id: PROJ_ID,
      session_id: "sess-run",
      status: "running",
      scheduled_at: "2026-04-20T12:00:00Z",
      missed_count: 0,
      spend_limit_nano_usd: 2_000_000_000,
      allow_unpriced: false,
      created_at: "2026-04-20T12:00:00Z",
    };
    const [unlinked, setUnlinked] = createSignal<WatchRun>({
      ...activeRun,
      run_id: "unlinked",
      watch_id: queuedStanding.watch_id,
      watch_name: queuedStanding.name,
      status: "pending",
      session_id: undefined,
    });
    const derivedWatch = makeAgentWatch({
      handle: "watch-derived",
      derived: true,
      keepable: false,
      source_process_id: "proc-bg-1",
    });
    const plainKeepable = makeAgentWatch({
      handle: "watch-keepable",
      keepable: true,
    });
    const proposalReplace = makeAgentWatch({
      handle: "watch-prop-live",
      standing_draft: {
        name: "Deploy check",
        prompt: "Updated deploy check",
        replaces: liveStanding.watch_id,
      },
    });
    const proposalDismiss = makeAgentWatch({
      handle: "watch-prop-dismiss",
      standing_draft: {
        name: "Dismissable check",
        prompt: "Check later",
      },
    });

    const liveCancelWatch = vi.fn(async (_sid: string, handle: string) => {
      if (handle === "watch-keepable") {
        throw new Error("cancel failed");
      }
      return {
        watch: { ...proposalDismiss, handle, state: "terminal" as const },
        receipt: {
          receipt_id: "rec-dismiss",
          handle,
          terminal_outcome: "dismissed" as const,
          recorded_at: "2026-04-20T12:01:00Z",
        },
      };
    });
    const liveKeepWatch = vi.fn(async () => ({
      standing_watch: liveStanding,
      receipt: {
        receipt_id: "rec-kept",
        handle: "watch-prop-live",
        terminal_outcome: "kept" as const,
        standing_watch_id: liveStanding.watch_id,
        recorded_at: "2026-04-20T12:01:00Z",
      },
    }));

    const liveClient = stubClient({
      cancelWatch: liveCancelWatch,
      keepWatch: liveKeepWatch,
      listWatches: vi.fn(async () => ({ watches: [] })),
    });
    const onStopProc = vi.fn();
    const onOpenChat = vi.fn();
    const onSelectSW = vi.fn();
    const onPrefill = vi.fn();

    const actions = createActivityActions(() => liveClient);
    render(() => (
      <ActivityLiveSection actions={actions}
        runningGroups={[
          {
            sessionId: SESS_ID,
            sessionTitle: "Build session",
            sessionArchived: true,
            processes: [
              {
                process_id: "proc-bg-1",
                project_id: PROJ_ID,
                session_id: SESS_ID,
                session_archived: true,
                running: true,
                command: "npm run dev",
                working_dir: "/workspace/app",
                ports: ["3000", "3001"],
                started_at: "2026-04-20T12:00:00Z",
              },
            ],
          },
        ]}
        liveAgentWatches={[
          derivedWatch,
          plainKeepable,
          proposalReplace,
          proposalDismiss,
        ]}
        outstandingRuns={[activeRun, unlinked()]}
        standingById={new Map([
          [liveStanding.watch_id, liveStanding],
          [queuedStanding.watch_id, queuedStanding],
        ])}
        highlightedSessionId={SESS_ID}
        isDisconnected={false}
        isStopping={() => false}
        stopError={(pid) => (pid === "proc-bg-1" ? "SIGTERM timed out" : null)}
        client={() => liveClient}
        onStopProcess={onStopProc}
        onOpenSession={onOpenChat}
        onSelectStandingWatch={onSelectSW}
        onPrefillFromAgentWatch={onPrefill}
      />
    ));

    expect(screen.getByTestId("project-running-ports-proc-bg-1").textContent).toBe(
      "Ports 3000, 3001",
    );
    expect(
      screen.getByTestId("project-running-stop-error-proc-bg-1").textContent,
    ).toBe("SIGTERM timed out");

    fireEvent.click(screen.getByTestId("project-running-open-chat-proc-bg-1"));
    flush();
    expect(onOpenChat).toHaveBeenCalledWith(SESS_ID);
    fireEvent.click(screen.getByTestId("project-running-stop-proc-bg-1"));
    flush();
    expect(onStopProc).toHaveBeenCalledTimes(1);

    const independent = screen.getByTestId("activity-queued-run-unlinked");
    const open = independent.querySelector("button")!;
    open.focus();
    expect(independent.textContent).toContain("Pending");
    flush(() => setUnlinked(run => ({ ...run, status: "queued", reserved_at: run.created_at })));
    expect(independent.textContent).toContain("Starting");
    expect(document.activeElement).toBe(open);
    flush(() => setUnlinked(run => ({ ...run, status: "running" })));
    expect(independent.querySelectorAll("button")).toHaveLength(1);
    expect(independent.textContent).toContain("Running");
    fireEvent.click(open);
    expect(onOpenChat).toHaveBeenCalledTimes(1);
    expect(onSelectSW).toHaveBeenCalledTimes(1);
    expect(onSelectSW).toHaveBeenLastCalledWith(queuedStanding.watch_id);

    fireEvent.click(screen.getByTestId("activity-live-run-watch-sess-run"));
    flush();
    expect(onSelectSW).toHaveBeenCalledTimes(2);
    expect(onSelectSW).toHaveBeenLastCalledWith(liveStanding.watch_id);

    fireEvent.click(screen.getByTestId("activity-watch-keep-watch-keepable"));
    flush();
    expect(onPrefill).toHaveBeenCalledWith(plainKeepable);

    fireEvent.click(screen.getByTestId("activity-watch-cancel-watch-keepable"));
    flush();
    expect(liveCancelWatch).toHaveBeenCalledWith(SESS_ID, plainKeepable.handle);
    expect(screen.getByTestId<HTMLButtonElement>("activity-watch-cancel-watch-keepable").disabled).toBe(true);
    expect(screen.getByTestId<HTMLButtonElement>("activity-proposal-keep-watch-prop-live").disabled).toBe(false);
    await waitFor(() => {
      expect(
        screen.getByTestId("activity-watch-error-watch-keepable").textContent,
      ).toBe("cancel failed");
    });

    expect(screen.getByTestId<HTMLButtonElement>("activity-watch-cancel-watch-keepable").disabled).toBe(false);
    fireEvent.click(screen.getByTestId("activity-proposal-edit-watch-prop-live"));
    flush();
    expect(onPrefill).toHaveBeenCalledWith(proposalReplace);

    fireEvent.click(screen.getByTestId("activity-proposal-keep-watch-prop-live"));
    flush();
    await waitFor(() => {
      expect(liveKeepWatch).toHaveBeenCalledWith(
        SESS_ID,
        "watch-prop-live",
        {
          revision: 2, target: { kind: "new_chat" }, workflow_id: "default", model_id: "mock:fast",
          min_gap_minutes: 15, allow_unpriced: false, daily_run_cap: 8,
          run_spend_limit_nano_usd: 2_000_000_000, time_zone: "UTC",
        },
      );
    });

    fireEvent.click(
      screen.getByTestId("activity-proposal-dismiss-watch-prop-dismiss"),
    );
    flush();
    await waitFor(() => {
      expect(liveCancelWatch).toHaveBeenCalledWith(SESS_ID, "watch-prop-dismiss");
    });
  });

  it("shows proposal instruction preview in ActivityLiveSection and requires Review changes when omitted or truncated", () => {
    const shortProposal = makeAgentWatch({
      watch_id: "00000000-0000-4000-8000-000000000601",
      handle: "watch-act-short",
      standing_draft: { name: "Short activity check", prompt: "Summarize nightly build" },
    });
    const multilineProposal = makeAgentWatch({
      watch_id: "00000000-0000-4000-8000-000000000602",
      handle: "watch-act-multi",
      standing_draft: { name: "Multi activity check", prompt: "Summarize nightly build\nThen post release notes" },
    });
    const keepWatch = vi.fn();
    const client = stubClient({ keepWatch, listWatches: vi.fn(async () => ({ watches: [] })) });
    const onPrefill = vi.fn();
    const actions = createActivityActions(() => client);

    render(() => (
      <ActivityLiveSection
        actions={actions}
        runningGroups={[]}
        liveAgentWatches={[shortProposal, multilineProposal]}
        outstandingRuns={[]}
        standingById={new Map()}
        highlightedSessionId={null}
        isDisconnected={false}
        isStopping={() => false}
        stopError={() => null}
        client={() => client}
        onStopProcess={vi.fn()}
        onOpenSession={vi.fn()}
        onSelectStandingWatch={vi.fn()}
        onPrefillFromAgentWatch={onPrefill}
      />
    ));

    expect(screen.getByTestId("activity-proposal-prompt-watch-act-short").textContent).toBe("Summarize nightly build");
    expect(screen.getByTestId("activity-proposal-keep-watch-act-short").textContent).toBe("Keep");

    expect(screen.getByTestId("activity-proposal-prompt-watch-act-multi").textContent).toBe("Summarize nightly build…");
    const reviewBtn = screen.getByTestId("activity-proposal-keep-watch-act-multi");
    expect(reviewBtn.textContent).toBe("Review changes");
    fireEvent.click(reviewBtn);
    flush();
    expect(onPrefill).toHaveBeenCalledWith(multilineProposal);
    expect(keepWatch).not.toHaveBeenCalled();
  });

  it("mounts real proposal slot in ChatTopChromeStack and requires full review when prompt content is omitted or truncated", async () => {
    const keepWatch = vi.fn(async () => ({
      standing_watch: makeStandingWatch(),
      receipt: { handle: "watch-short", state: "terminal" as const, terminal_outcome: "kept" as const },
    }));
    const longPrompt = "A".repeat(110);
    const multiline = makeAgentWatch({
      watch_id: "00000000-0000-4000-8000-000000000701",
      handle: "watch-multi",
      created_at: "2026-04-20T10:01:00Z",
      standing_draft: { name: "Multi", prompt: "Summarize build\nAlso trigger release notes" },
    });
    const truncated = makeAgentWatch({
      watch_id: "00000000-0000-4000-8000-000000000702",
      handle: "watch-long",
      created_at: "2026-04-20T10:02:00Z",
      standing_draft: { name: "Long", prompt: longPrompt },
    });
    const short = makeAgentWatch({
      watch_id: "00000000-0000-4000-8000-000000000703",
      handle: "watch-short",
      created_at: "2026-04-20T10:03:00Z",
      standing_draft: { name: "Short", prompt: "Summarize build" },
    });
    const client = stubClient({
      keepWatch,
      listWatches: async () => ({ watches: [multiline, truncated, short] }),
      getProjectWatchSnapshot: async () => ({ watches: [] }),
    });
    await refreshSessionWatches(client, SESS_ID);

    const opened = vi.fn();
    const unregister = registerOpenRunningStageSink(opened);
    try {
      const first = render(() => {
        const proposalSlot = createWatchProposalSlot({
          sessionId: () => SESS_ID,
          projectId: () => PROJ_ID,
          client: () => client,
          announceLive: () => false,
        });
        return (
          <ChatTopChromeStack
            session={{ present: () => false, children: () => null }}
            spend={{ present: () => false, children: () => null }}
            notifications={{ present: () => false, children: () => null }}
            proposal={proposalSlot}
            verify={{ present: () => false, children: () => null }}
          />
        );
      });

      expect(screen.getByTestId("watch-proposal-prompt-watch-multi").textContent).toBe("Summarize build…");
      expect(screen.queryByTestId("watch-proposal-keep-watch-multi")).toBeNull();
      expect(screen.queryByTestId("watch-proposal-keep-watch-long")).toBeNull();

      fireEvent.click(screen.getByTestId("watch-proposal-review-watch-multi"));
      expect(opened).toHaveBeenCalledWith(expect.objectContaining({
        prefillFromWatch: expect.objectContaining({ handle: "watch-multi", reviewChanges: true }),
      }));

      // The truncated single-line proposal also requires review and opens with its full text preserved.
      expect(screen.getByTestId("watch-proposal-prompt-watch-long").textContent).toMatch(/^A+…$/);
      fireEvent.click(screen.getByTestId("watch-proposal-review-watch-long"));
      expect(opened).toHaveBeenCalledWith(expect.objectContaining({
        prefillFromWatch: expect.objectContaining({ handle: "watch-long", reviewChanges: true }),
      }));
      expect(keepWatch).not.toHaveBeenCalled();
      expect(sessionWatchesFor(SESS_ID).byHandle.get("watch-long")?.standing_draft?.prompt).toBe(longPrompt);
      first.unmount();

      // Positive control: short single-line proposal alone permits direct Keep.
      await refreshSessionWatches(
        stubClient({ listWatches: async () => ({ watches: [short] }) }),
        SESS_ID,
      );
      render(() => {
        const proposalSlot = createWatchProposalSlot({
          sessionId: () => SESS_ID,
          projectId: () => PROJ_ID,
          client: () => client,
          announceLive: () => false,
        });
        return (
          <ChatTopChromeStack
            session={{ present: () => false, children: () => null }}
            spend={{ present: () => false, children: () => null }}
            notifications={{ present: () => false, children: () => null }}
            proposal={proposalSlot}
            verify={{ present: () => false, children: () => null }}
          />
        );
      });
      fireEvent.click(screen.getByTestId("watch-proposal-keep-watch-short"));
      await waitFor(() => expect(keepWatch).toHaveBeenCalledOnce());
    } finally {
      unregister();
    }
  });

  it("skips host update on unchanged edit save while warning and submitting on real edits", async () => {
    const existing = makeStandingWatch({ state: "enabled", revision: 5, name: "Hourly check" });
    const updated = makeStandingWatch({ ...existing, revision: 6, name: "Hourly check v2" });
    const updateStandingWatch = vi.fn().mockResolvedValue(updated);
    const client = stubClient({
      updateStandingWatch,
      listWorkflows: async () => ["default"],
      getProject: async () => ({ id: PROJ_ID, roots: [{ id: "app", label: "App", path: "/app" }] }),
    });
    upsertStandingWatchInStore(existing);

    const saved1 = vi.fn();
    const seed = seedFromExistingStandingWatch(existing);
    const first = render(() => (
      <StandingWatchEditor projectId={PROJ_ID} seed={seed} existingWatch={existing}
        client={() => client} canSave onSaved={saved1} onCancel={vi.fn()} onDiscard={vi.fn()} onReload={vi.fn()} />
    ));

    expect(screen.getByTestId("standing-watch-edit-cancel-hint")).toBeTruthy();

    // Unchanged save (including whitespace-only padding around the name) must not issue a host write.
    fireEvent.input(screen.getByTestId("standing-watch-name-input"), { target: { value: "  Hourly check  " } });
    flush();
    fireEvent.submit(screen.getByTestId("standing-watch-editor"));
    await waitFor(() => expect(saved1).toHaveBeenCalledWith(existing));
    expect(updateStandingWatch).not.toHaveBeenCalled();
    first.unmount();

    // Real edit submits the actual patch.
    const saved2 = vi.fn();
    render(() => (
      <StandingWatchEditor projectId={PROJ_ID} seed={seed} existingWatch={existing}
        client={() => client} canSave onSaved={saved2} onCancel={vi.fn()} onDiscard={vi.fn()} onReload={vi.fn()} />
    ));
    fireEvent.input(screen.getByTestId("standing-watch-name-input"), { target: { value: "Hourly check v2" } });
    flush();
    fireEvent.submit(screen.getByTestId("standing-watch-editor"));
    await waitFor(() => expect(saved2).toHaveBeenCalledWith(updated));
    expect(updateStandingWatch).toHaveBeenCalledOnce();
    expect(updateStandingWatch).toHaveBeenCalledWith(PROJ_ID, existing.watch_id, {
      revision: 5,
      name: "Hourly check v2",
    });
  });
});
