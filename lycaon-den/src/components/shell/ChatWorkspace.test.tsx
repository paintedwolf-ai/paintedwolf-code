import { render } from "@solidjs/testing-library";
import { For, Show, createEffect, createSignal, flush } from "solid-js";
import type { ComponentProps } from "@solidjs/web";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ChatWorkspace } from "./ChatWorkspace.tsx";
import { upsertAgentWatchInStore } from "../../watches/watches-store.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { createSettingsStore } from "../../store/settings-store.ts";
import type { ChatView } from "../chatview/ChatView.tsx";
import type { ChatTabRail } from "../nav/ChatTabRail.tsx";
import type { ChatTopChromeStack } from "../nav/ChatTopChromeStack.tsx";
import type { SpendCeilingReachedNudge } from "../SpendCeilingReachedNudge.tsx";
import type { SpendCeilingApproachingNudge } from "../SpendCeilingApproachingNudge.tsx";
import type { NoticeRail } from "../NoticeRail.tsx";
import type { SessionProtectionBanners } from "./SessionProtectionBanners.tsx";
import type { DraftPromoteBanner } from "../home/DraftPromoteBanner.tsx";
import type { NoFolderBanner } from "../home/NoFolderBanner.tsx";
import type { NoProviderCard } from "../NoProviderCard.tsx";
import type { VerifyTestNudge } from "../VerifyTestNudge.tsx";

const seams = vi.hoisted(() => ({
  chat: null as unknown as ComponentProps<typeof ChatView>, rail: null as unknown as ComponentProps<typeof ChatTabRail>,
  stack: null as unknown as ComponentProps<typeof ChatTopChromeStack>, reached: null as unknown as ComponentProps<typeof SpendCeilingReachedNudge>,
  approaching: null as unknown as ComponentProps<typeof SpendCeilingApproachingNudge>, notices: null as unknown as ComponentProps<typeof NoticeRail>,
  protection: null as unknown as ComponentProps<typeof SessionProtectionBanners>, promote: null as unknown as ComponentProps<typeof DraftPromoteBanner>,
  folder: null as unknown as ComponentProps<typeof NoFolderBanner>, provider: null as unknown as ComponentProps<typeof NoProviderCard>,
  verify: null as unknown as ComponentProps<typeof VerifyTestNudge>, limits: vi.fn(async () => ({ project: "host" })),
  chatThrows: false,
}));
vi.mock("../chatview/ChatView.tsx", () => ({ ChatView: (p: typeof seams.chat) => { if (seams.chatThrows) throw new Error("render failed"); createEffect(() => ({ ...p }), (next) => { seams.chat = next; }); return <div data-testid="chat-boundary">{p.sessionId}</div>; } }));
vi.mock("../nav/ChatTabRail.tsx", () => ({ ChatTabRail: (p: typeof seams.rail) => { createEffect(() => ({ ...p }), (next) => { seams.rail = next; }); return <>{p.dock}</>; } }));
vi.mock("../nav/ChatTopChromeStack.tsx", () => ({ ChatTopChromeStack: (p: typeof seams.stack) => {
  createEffect(() => ({ ...p }), (next) => { seams.stack = next; });
  return <For each={Object.values(p)}>{(slot) => <Show when={slot.present()}>{slot.children()}</Show>}</For>;
} }));
vi.mock("../SpendCeilingReachedNudge.tsx", () => ({ spendCeilingReachedNotice: () => ({}), SpendCeilingReachedNudge: (p: typeof seams.reached) => { createEffect(() => ({ ...p }), (next) => { seams.reached = next; }); return null; } }));
vi.mock("../SpendCeilingApproachingNudge.tsx", () => ({ spendCeilingApproachingVisible: () => true, SpendCeilingApproachingNudge: (p: typeof seams.approaching) => { createEffect(() => ({ ...p }), (next) => { seams.approaching = next; }); return null; } }));
vi.mock("../NoticeRail.tsx", () => ({ NoticeRail: (p: typeof seams.notices) => { createEffect(() => ({ ...p }), (next) => { seams.notices = next; }); return null; } }));
vi.mock("./SessionProtectionBanners.tsx", () => ({ sessionProtectionPresent: () => true, SessionProtectionBanners: (p: typeof seams.protection) => { createEffect(() => ({ ...p }), (next) => { seams.protection = next; }); return null; } }));
vi.mock("../home/DraftPromoteBanner.tsx", () => ({ DraftPromoteBanner: (p: typeof seams.promote) => { createEffect(() => ({ ...p }), (next) => { seams.promote = next; }); return null; } }));
vi.mock("../home/NoFolderBanner.tsx", () => ({ NoFolderBanner: (p: typeof seams.folder) => { createEffect(() => ({ ...p }), (next) => { seams.folder = next; }); return null; } }));
vi.mock("../NoProviderCard.tsx", () => ({ NoProviderCard: (p: typeof seams.provider) => { createEffect(() => ({ ...p }), (next) => { seams.provider = next; }); return null; } }));
vi.mock("../VerifyTestNudge.tsx", () => ({ VerifyTestNudge: (p: typeof seams.verify) => { createEffect(() => ({ ...p }), (next) => { seams.verify = next; }); return null; } }));
vi.mock("../../settings/extensions/verify-test-suggestion.ts", () => ({ createVerifyTestSuggestion: () => ({ suggesting: () => true }) }));
vi.mock("../../notices/notice-select.ts", () => ({ hasSharedNotices: () => true, selectSessionNotices: () => [{ id: "notice" }] }));
vi.mock("../../platform/connection/app-connection.ts", () => ({ getLycaonClient: () => ({ getLimitsSettings: seams.limits }) }));

function mountChat() {
  const appStore = createAppStore();
  appStore.actions.setSidecarStatus("connected");
  appStore.actions.setCurrentSession({ id: "session", project_id: "project", status: "idle", ui: { protection: { isolation_degraded: true } } } as never);
  const shell = createShellStore("connected"); shell.commitStageScope({ projectId: "project", sessionId: "session", initialPrompt: true });
  const settingsStore = createSettingsStore();
  const [active, setActive] = createSignal(true);
  const [pending, setPending] = createSignal(false);
  const [presented, setPresented] = createSignal(true);
  const actions = { sendPrompt: vi.fn(async () => undefined), stopChat: vi.fn(async () => undefined), resumeSpendLimitedChat: vi.fn(async () => undefined) };
  const [selectedWorkerId] = createSignal<string | null>("worker");
  const [worklogOpen] = createSignal(true);
  const sessionDrawer = { selectedWorkerId, worklogOpen, openWorklog: vi.fn(), openWorkers: vi.fn() };
  const callbacks = { onPromote: vi.fn(), dismissDraftPromoteBanner: vi.fn(), dismissNoFolderBanner: vi.fn(),
    addFolderToActiveProject: vi.fn(async () => undefined), onOpenBudgets: vi.fn(), onOpenProviders: vi.fn(), onOpenTests: vi.fn(), onOpenFiles: vi.fn() };
  const notices = { index: () => new Map(), dismiss: vi.fn(), dismissScope: vi.fn() };
  const showWindowNav = vi.fn(async () => true);
  render(() => <ChatWorkspace shell={shell} appStore={appStore} recents={{} as never} projects={{} as never}
    chat={{ projectId: "project", sessionId: "session" }} pending={pending} surfaceActive={active} sessionPresented={presented}
    settingsStore={settingsStore} costStore={{ state: { session: { estimated_nano_usd: 3e9 } } } as never} notices={notices as never}
    actions={actions as never} sessionDrawer={sessionDrawer} panes={{  windowNavCollapsed: () => true,
      navTouchesChat: () => false, navAutomaticallyCollapsed: () => false, contextHidden: () => false, navSide: () => "left",
      showWindowNav, conversationSeam: () => false,
      windowEdgeClaims: () => [{ side: "right", chrome: "drawn", owner: true, narrow: true }] } as never}
    onboarding={{ showNoProviderBanner: () => true, providerGap: () => "missing-provider" as never }}
    projectDirForChat={() => "/garden"} splitLive={() => true} notificationStack={() => <div>Shared notice</div>}
    showPromoteNudge={() => true} showNoFolderBanner={() => true} {...callbacks} />);
  return { appStore, settingsStore, actions, sessionDrawer, callbacks, notices, setActive, setPending, setPresented, showWindowNav };
}

beforeEach(() => vi.clearAllMocks());
describe("chat workspace composition", () => {
  it("preserves the chat and worker binding while visibility changes", () => {
    const { setActive, setPending, sessionDrawer, actions, showWindowNav } = mountChat();
    expect(seams.chat.sessionId).toBe("session"); expect(seams.chat.projectId).toBe("project");
    expect(seams.chat.projectDir).toBe("/garden"); expect(seams.chat.hasInitialPrompt).toBe(true);
    expect(seams.chat.onSend).toBe(actions.sendPrompt); expect(seams.chat.onStop).toBe(actions.stopChat);
    expect(seams.chat.onOpenWorker).toBe(sessionDrawer.openWorkers);
    expect(seams.rail.worklogOpen).toBe(true); expect(seams.rail.onOpenWorklog).toBe(sessionDrawer.openWorklog);
    flush(() => setActive(false)); expect(seams.chat.surfaceActive).toBe(false);
    flush(() => setPending(true)); expect(document.querySelector('.den-shell-stage--chat')?.getAttribute("data-boot")).toBe("ready");
    expect(seams.rail.navCollapsed).toBe(true); expect(seams.rail.navSplitFallback).toBe(true);
    seams.rail.onNavExpand?.(); expect(showWindowNav).toHaveBeenCalledOnce();
  });

  it("has the hidden chat serve its session's tabs until the store holds another session", () => {
    const { setActive, setPresented } = mountChat();
    flush(() => setActive(false));
    expect(seams.chat.servesSessionTabs).toBe(true);
    flush(() => setPresented(false));
    expect(seams.chat.servesSessionTabs).toBe(false);
  });

  it("routes notices, recovery limits, and project nudges to their owning scope", async () => {
    const { appStore, notices, settingsStore, callbacks, actions } = mountChat();
    expect(seams.notices.announceLive).toBe(true);
    flush(() => appStore.actions.setLLMCallStatus({ call_id: "c1", session_id: "session", provider: "mock", model: "mock", status: "active", tokens: {} } as never));
    expect(seams.notices.announceLive).toBe(false);
    seams.notices.onDismiss?.("notice");
    expect(notices.dismiss).toHaveBeenCalledWith("notice");
    await seams.reached.onResume?.(); expect(actions.resumeSpendLimitedChat).toHaveBeenCalledWith({ projectId: "project", sessionId: "session" });
    seams.reached.onOpenBudgets?.(); expect(callbacks.onOpenBudgets).toHaveBeenCalledOnce();
    const projectLimits = { max_session_usd: 12 } as never;
    flush(() => seams.reached.onLimitsUpdated?.({ scope: "project", limits: projectLimits }));
    expect(settingsStore.state.effectiveLimits?.projectId).toBe("project");
    expect(settingsStore.state.effectiveLimits?.limits).toEqual(projectLimits);
    seams.approaching.onLimitsUpdated?.({ scope: "global", limits: projectLimits });
    await vi.waitFor(() => expect(settingsStore.state.limits).toEqual(projectLimits)); expect(seams.limits).toHaveBeenCalledWith("project");
    seams.promote.onPromote(); seams.promote.onDismiss(); seams.folder.onAddFolder(); seams.folder.onDismiss();
    expect(callbacks.onPromote).toHaveBeenCalledWith("project"); expect(callbacks.dismissDraftPromoteBanner).toHaveBeenCalledWith("project");
    expect(callbacks.dismissNoFolderBanner).toHaveBeenCalledWith("project"); expect(callbacks.addFolderToActiveProject).toHaveBeenCalledOnce();
    seams.provider.onOpenProviders(); seams.verify.onOpenSettings?.(); flush(() => seams.provider.onDismiss?.());
    expect(callbacks.onOpenProviders).toHaveBeenCalledOnce(); expect(callbacks.onOpenTests).toHaveBeenCalledOnce();
    expect(seams.stack.provider?.present()).toBe(false);
    seams.protection.onDismiss?.("isolation_degraded" as never);
  });

  it("scopes a failed chat render to its stage and keeps the tab rail", () => {
    const logged = vi.spyOn(console, "error").mockImplementation(() => {});
    seams.chatThrows = true;
    try {
      seams.rail = null as never;
      mountChat();
      expect(document.querySelector('[data-testid="critical-stop"]')?.getAttribute("data-code")).toBe("VIEW_RENDER_FAILED");
      expect(seams.rail).not.toBeNull();
    } finally {
      seams.chatThrows = false;
      logged.mockRestore();
    }
  });

  it("mounts pending watch proposals in the real ChatWorkspace top chrome", () => {
    const proposalWatch = {
      watch_id: "00000000-0000-4000-8000-000000000801",
      handle: "watch-cw-1",
      owner_kind: "session" as const,
      project_id: "project",
      session_id: "session",
      state: "live" as const,
      delivery: "collect" as const,
      repeat: true,
      keepable: true,
      derived: false,
      conditions: [{ kind: "timer" as const, every_minutes: 90 }],
      condition_summary: "Every 90 minutes",
      revision: 1,
      created_at: "2026-04-20T10:00:00Z",
      updated_at: "2026-04-20T10:00:00Z",
      expires_at: "2099-04-20T10:00:00Z",
      standing_draft: { name: "Build check", prompt: "Check build" },
    };
    try {
      mountChat();
      expect(seams.stack.proposal?.present()).toBe(false);
      flush(() => upsertAgentWatchInStore(proposalWatch));
      expect(seams.stack.proposal?.present()).toBe(true);
      expect(document.querySelector('[data-testid="watch-proposal-card-watch-cw-1"]')).toBeTruthy();
    } finally {
      flush(() => upsertAgentWatchInStore({ ...proposalWatch, state: "terminal", revision: 2 }));
    }
  });
});
