import { navigateFromActivity } from "../../platform/navigation/activity-navigation.ts";
import { DEFAULT_HOME_SECTION, type HomeSection } from "../../home/home-model.ts";
import { createEffect, createSignal, createStore, onCleanup } from "solid-js";
import { focusWithoutScroll } from "../../platform/interaction/focus.ts";
import { DEFAULT_PROJECT_CONTEXT_SECTION, DEFAULT_SETTINGS_SECTION, type AdvancedSettingsTab, type GeneralSettingsTab, type ProjectContextSection } from "../../settings/settings-nav-model.ts";
import { navDockTray, type NavDockTray } from "../../shell/nav-dock-tray.ts";
import { routedReturnFor, type RoutedReturn } from "../../shell/routed-return.ts";
import { focusRegion } from "../../shortcuts/focus-region.ts";
import { createPresentationIntent } from "../../ui/presentation.ts";
import { isPresented } from "../../ui/presented.ts";
import { CONTEXT_NAV_ITEM_ID, type ContextNavItemId, type SettingsSection } from "../../../shared/shell-vocabulary.generated.ts";

// Full-stage navigation has one foreground value.
export type ShellNav =
  | "projects"
  | "settings"
  | "context"
  | "chats";
export type Nav = ShellNav | ContextNavItemId;

/** Exhaustive table of full-stage navigation surfaces left by sidebar nav and Escape. */
const FULL_STAGE_NAV = {
  projects: false,
  chats: false,
  search: false,
  running: false,
  settings: true,
  context: true,
  files: true,
  security: true,
  cost: true,
  artifacts: true,
  blueprints: true,
  extensions: true,
} as const satisfies Record<Nav, boolean>;

/** A one-shot tab request for the Settings section being opened. */
export type SettingsTabRequest = { general?: GeneralSettingsTab; advanced?: AdvancedSettingsTab };

export type ShellNavigation = ReturnType<typeof createShellNavigationState>;

export function createShellNavigationState(
  activeProjectId: () => string | null,
  revealContext: () => void = () => {},
) {
  const [homeSection, setHomeSection] = createSignal<HomeSection>(DEFAULT_HOME_SECTION);
  let current = { foreground: "projects" as Nav, layoutRaised: false };
  const [published, publish] = createStore(current);
  const updateNavigation = (patch: Partial<typeof current>) => {
    current = { ...current, ...patch };
    publish((next) => { Object.assign(next, patch); });
  };
  // Navigation actions can compose before Solid publishes the next frame.
  const nav = () => { void published.foreground; return current.foreground; };
  const navigationIntent = createPresentationIntent();
  onCleanup(navigationIntent.dispose);
  createEffect(activeProjectId, navigationIntent.cancel, { defer: true });
  let settingsReturnFocus: HTMLElement | null = null;
  let settingsReturnNav: Nav = "projects";
  /** Layout and Settings share one tray slot. */
  const dockTray = (): NavDockTray => {
    void published.layoutRaised;
    return navDockTray({
      settingsForeground: nav() === "settings",
      layoutRaised: current.layoutRaised,
    });
  };

  const visitStage = (next: Nav, open: () => void, project = activeProjectId()) =>
    navigateFromActivity(open, next === CONTEXT_NAV_ITEM_ID.RUNNING ? project ?? undefined : undefined);

  const setNav = (next: Nav) => visitStage(next, () => {
    navigationIntent.cancel();
    if (next !== "projects") revealContext();
    if ((next === "settings" || next === "context") && nav() !== "settings" && nav() !== "context") {
      settingsReturnNav = nav();
      settingsReturnFocus = document.activeElement instanceof HTMLElement
        ? document.activeElement
        : null;
    }
    updateNavigation(next === "settings" ? { foreground: next, layoutRaised: false } : { foreground: next });
  });

  // Routed visits retain a return target until navigation leaves the stage.
  const [routedReturn, setRoutedReturn] = createSignal<RoutedReturn<Nav> | null>(null);
  // Opening the stage can clear the previous return target.
  const routeToStage = (stage: Nav, open: () => void) => {
    const from = nav();
    open();
    const record = routedReturnFor(from, stage);
    if (record) setRoutedReturn(record);
  };
  createEffect(() => {
    const record = routedReturn();
    return record != null && nav() !== record.stage;
  }, (leftStage) => {
    if (leftStage) setRoutedReturn(null);
  });

  const [settingsSection, setSettingsSection] = createSignal<SettingsSection>(DEFAULT_SETTINGS_SECTION);
  const [generalInitialTab, setGeneralInitialTab] = createSignal<GeneralSettingsTab | undefined>();
  const [advancedInitialTab, setAdvancedInitialTab] = createSignal<AdvancedSettingsTab | undefined>();
  const [contextSection, setContextSection] = createSignal<ProjectContextSection>(DEFAULT_PROJECT_CONTEXT_SECTION);
  /** Tab requests apply to one Settings visit. */
  const selectSettingsSection = (section: SettingsSection, tab: SettingsTabRequest = {}) => {
    setGeneralInitialTab(tab.general);
    setAdvancedInitialTab(tab.advanced);
    setSettingsSection(section);
  };
  const openSettings = (section: SettingsSection = DEFAULT_SETTINGS_SECTION, tab?: SettingsTabRequest) => {
    selectSettingsSection(section, tab);
    setNav("settings");
  };
  const openContextSection = (section: ProjectContextSection) => {
    setContextSection(section);
    setNav("context");
  };

  const openLayoutTray = () => {
    if (nav() === "settings") setNav("projects");
    updateNavigation({ layoutRaised: true });
  };
  const closeLayoutTray = () => updateNavigation({ layoutRaised: false });
  const toggleLayoutTray = () => {
    if (dockTray() === "layout") closeLayoutTray();
    else openLayoutTray();
  };
  // Sidebar navigation and Escape leave full-stage surfaces.
  const isSettingsNav = () => FULL_STAGE_NAV[nav()];

  const closeSettingsNav = () => {
    const returnFocus = settingsReturnFocus;
    settingsReturnFocus = null;
    const returnNav = nav() === "settings" || nav() === "context" ? settingsReturnNav : "projects";
    settingsReturnNav = "projects";
    setNav(returnNav);
    queueMicrotask(() => {
      queueMicrotask(() => {
        if (returnFocus?.isConnected && isPresented(returnFocus)) {
          focusWithoutScroll(returnFocus);
          if (document.activeElement === returnFocus) return;
        }
        if (!focusRegion("composer")) focusRegion("sidebar");
      });
    });
  };

  return {
    homeSection, setHomeSection,
    nav, setNav, visitStage, navigationIntent, dockTray, closeLayoutTray,
    toggleLayoutTray, isSettingsNav, closeSettingsNav, routedReturn, routeToStage,
    settingsSection, generalInitialTab, advancedInitialTab, contextSection,
    selectSettingsSection, openSettings, openContextSection,
  };
}
