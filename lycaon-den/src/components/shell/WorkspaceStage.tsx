import { createShellWorkspaceContext } from "./shell-workspace-context.ts";
import { createShellNavigationState } from "./shell-navigation-state.ts";
import { createShellOnboarding } from "./shell-onboarding.tsx";
import { createShellSessionDrawer } from "./shell-session-drawer.ts";
import { createShellSearchNavigation } from "./shell-search-navigation.ts";
import { createShellSearchState } from "./shell-search-state.ts";
import { type ShellScope } from "./shell-scope.ts";
import { createShellPeerWindows } from "./shell-peer-windows.ts";
import { createSessionNavigation } from "./session-navigation.ts";
import { createProjectLifecycle } from "./project-lifecycle.ts";
import { createProjectRemoval } from "./project-removal.ts";
import { recordCreatedSessionInRecents } from "../../chat/session/session-lifecycle.ts";
import {
  deleteSession,
  setSessionArchived,
  setSessionPinned,
} from "../../chat/session/session-retirement.ts";
import { type HomeSection } from "../../home/home-model.ts";
import {
  cancelItemWindowDrag,
  closeCurrentPeerWindow,
  finishItemWindowDrag,
  moveItemWindowDrag,
  supportsNativeFileTabTransfer,
} from "../../platform/windows/item-windows.ts";
import { isTauriRuntime } from "../../platform/runtime.ts";
import { windowSubject } from "../../platform/windows/window-subject.ts";
import { type ProjectSummary } from "../../project/project-summary.ts";
import { type ProjectContextSection } from "../../settings/settings-nav-model.ts";
import { type AttentionStore } from "../../store/attention-store.ts";
import { type CostStore } from "../../store/cost-store.ts";
import { type SettingsStore } from "../../store/settings-store.ts";
import {
  SURFACE_HOME,
  SURFACE_SETTINGS,
  parseStageSurfaceKey,
} from "../../ui/resident-surfaces.ts";
import type { HomeLaunchController } from "./home-launch-controller.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { HomeView } from "../home/HomeView.tsx";
import {
  clearFilesHotExitSuppress,
  suppressFilesHotExitWrite,
} from "../../files/documents/files-hot-exit.ts";
import { projectFilesState } from "../../files/documents/files-buffer-state.ts";
import { ProjectChatsView } from "../project/ProjectChatsView.tsx";
import { ProjectContextView } from "../project/ProjectContextView.tsx";
import { SettingsView } from "../settings/SettingsView.tsx";
import { stageDefinition } from "../stage/stage-registry.tsx";
import { CONTEXT_NAV_CATALOG, CONTEXT_NAV_ITEM_ID, type ContextNavItemId } from "../../../shared/shell-vocabulary.generated.ts";

type Props = Pick<ShellScope, "shell" | "appStore" | "projects" | "recents" | "activeChat"> & {
  surfaceKey: string;
  settingsStore: SettingsStore;
  costStore: CostStore;
  attention: AttentionStore;
  homeSection: () => HomeSection;
  setHomeSection: (section: HomeSection) => void;
  homeSummaries: () => ProjectSummary[];
  attentionIndex: () => ReturnType<AttentionStore["index"]>;
  navigation: Pick<
    ReturnType<typeof createShellNavigationState>,
    | "settingsSection"
    | "generalInitialTab"
    | "advancedInitialTab"
    | "contextSection"
    | "openSettings"
    | "selectSettingsSection"
    | "openContextSection"
    | "closeSettingsNav"
  >;
  searchArgs: ReturnType<typeof createShellSearchState>["searchArgs"];
  navigateFromSearch: ReturnType<typeof createShellSearchNavigation>["navigateFromSearch"];
  sessionNavigation: Pick<
    ReturnType<typeof createSessionNavigation>,
    | "startEmptySession"
    | "sessionRetirementDeps"
    | "openProject"
  >;
  projectLifecycle: Pick<ReturnType<typeof createProjectLifecycle>, "toggleStar" | "renameProject" | "openMoveDialog">;
  peerWindows: Pick<
    ReturnType<typeof createShellPeerWindows>,
    | "openFileInNewWindow"
    | "openFileWindow"
    | "beginFileWindowDrag"
    | "transferFileTab"
    | "detachStageToWindow"
  >;
  workspaceContext: Pick<ReturnType<typeof createShellWorkspaceContext>, "backFor" | "stageBack">;
  providerGap: ReturnType<typeof createShellOnboarding>["providerGap"];
  showConversation: () => Promise<unknown>;
  homeLaunch: HomeLaunchController;
  focusComposer: () => void;
  startOpenFolder: () => Promise<unknown>;
  openCloneDialog: () => void;
  deleteProject: ReturnType<typeof createProjectRemoval>;
  setFoldersPanelProjectId: (id: string) => void;
  settingsProjectDir: () => string | undefined;
  setSecurityScannersFeature: (enabled: boolean) => void;
  selectContextSection: (section: ProjectContextSection) => void;
  openProjectTrustSettings: () => void;
  openExtensionsSettings: () => void;
  openStageWithPlacement: (stage: ContextNavItemId, arrival: "routed" | "deliberate", open?: () => void) => void;
  openSearch: ReturnType<typeof createShellSearchState>["openSearch"];
  revealInTranscript: ReturnType<typeof createShellSessionDrawer>["revealInTranscript"];
};

export function WorkspaceStage(props: Props) {
  const {
    homeSection,
    setHomeSection,
    homeSummaries,
    attentionIndex,
    providerGap,
    showConversation,
    startOpenFolder,
    openCloneDialog,
    deleteProject,
    setFoldersPanelProjectId,
    settingsProjectDir,
    setSecurityScannersFeature,
    selectContextSection,
    openProjectTrustSettings,
    openExtensionsSettings,
    openStageWithPlacement,
    openSearch,
    revealInTranscript,
    searchArgs,
    navigateFromSearch,
    activeChat,
  } = props;
  const {
    settingsSection,
    generalInitialTab,
    advancedInitialTab,
    contextSection,
    openSettings,
    selectSettingsSection,
    openContextSection,
    closeSettingsNav,
  } = props.navigation;
  const { startEmptySession, sessionRetirementDeps, openProject } = props.sessionNavigation;
  const { toggleStar, renameProject, openMoveDialog } = props.projectLifecycle;
  const {
    openFileInNewWindow,
    openFileWindow,
    beginFileWindowDrag,
    transferFileTab,
    detachStageToWindow,
  } = props.peerWindows;
  const { backFor, stageBack } = props.workspaceContext;
  const openProvidersSettings = () => openSettings("providers");
  const itemSubject = windowSubject();
  const ProjectStage = (stageProps: { stage: ContextNavItemId; projectId: string | null }) => {
    const { stage, projectId } = stageProps;
    if (stage !== CONTEXT_NAV_ITEM_ID.SEARCH && !projectId) return null;
    const searchOrigin = () => projectId ?? searchArgs()?.originProjectId ?? null;
    const pid = () => stage === CONTEXT_NAV_ITEM_ID.SEARCH ? searchOrigin() : projectId;
    const definition = stageDefinition(stage);
    return definition.render({
      get projectId() {
        return pid();
      },
      get projectName() {
        const id = pid();
        return (id ? props.projects.byId(id)?.name?.trim() : undefined) || "Untitled project";
      },
      appStore: props.appStore,
      get roots() {
        const id = pid();
        return (id ? props.projects.byId(id)?.roots : undefined) ?? [];
      },
      get projects() {
        return props.projects.state.projects;
      },
      back: () => stageBack(stage),
      search: {
        get originProjectId() {
          return searchOrigin();
        },
        get seed() {
          return searchArgs()?.seed;
        },
        get replaceMode() {
          return searchArgs()?.replaceMode;
        },
        get serial() {
          return searchArgs()?.serial ?? 0;
        },
      },
      callbacks: {
        onOpenSession: (target) => void navigateFromSearch(target),
        onOpenCreatedSession: (target) => {
          void (async () => {
            await recordCreatedSessionInRecents(props.recents, target);
            await navigateFromSearch(target);
          })();
        },
        onCreateSupportingWorkflowSession: async ({ projectId, workflow }) => {
          await startEmptySession(
            { kind: "new-session", projectId },
            { armWorkflow: workflow },
          );
        },
        onOpenSettings: (section) => openSettings(section),
        onSearchNavigate: (target) => void navigateFromSearch(target),
        onOpenInNewWindow:
          stage === CONTEXT_NAV_ITEM_ID.FILES &&
          projectId &&
          isTauriRuntime()
            ? (key, position) =>
                key
                  ? openFileInNewWindow(key, position)
                  : void detachStageToWindow("files")
            : undefined,
        onOpenFileInNewWindow:
          stage === CONTEXT_NAV_ITEM_ID.FILES && projectId && isTauriRuntime()
            ? (rootId, path, title, fileId) =>
                openFileWindow({ rootId, path, title, fileId })
            : undefined,
        fileTabWindowDrag:
          stage === CONTEXT_NAV_ITEM_ID.FILES && projectId && isTauriRuntime()
            ? {
                begin: beginFileWindowDrag,
                move: moveItemWindowDrag,
                finish: finishItemWindowDrag,
                cancel: cancelItemWindowDrag,
                transfer: supportsNativeFileTabTransfer() ? transferFileTab : undefined,
            }
            : undefined,
        restoreFilesHotExit: itemSubject?.kind !== "file",
        onFileTabMovedOut:
          stage === CONTEXT_NAV_ITEM_ID.FILES && projectId && itemSubject?.kind === "file"
            ? () => {
                if (projectFilesState(projectId).order.length > 0) return;
                suppressFilesHotExitWrite(projectId);
                void closeCurrentPeerWindow().catch((err) => {
                  clearFilesHotExitSuppress(projectId);
                  console.debug("[item-window] close empty file window failed", err);
                });
              }
            : undefined,
        onRevealInTranscript: (target) => revealInTranscript(pid(), target),
        onOpenSearch: (args) =>
          openStageWithPlacement("search", "routed", () =>
            openSearch({ originProjectId: args.originProjectId, seed: args.seed })),
      },
    });
  };

  const key = props.surfaceKey;
  if (key === SURFACE_HOME) {
    return (
      <HomeView
        preparationClient={props.appStore.state.sidecarStatus === "connected" ? getLycaonClient() : null}
        summaries={homeSummaries()}
        section={homeSection()}
        onShowAllProjects={() => setHomeSection("all")}
        registry={props.projects.state.registry}
        providerGap={providerGap()}
        onOpenProviders={openProvidersSettings}
        onOpenDiagnostics={() => openSettings("debug", { advanced: "diagnostics" })}
        onSubmitIdea={(draft) => {
          props.homeLaunch.submit(draft);
          void showConversation();
        }}
        restoredComposition={props.homeLaunch.restoredComposition}
        onOpenLaunch={(launchId) => props.homeLaunch.open(launchId)}
        onOpenFolder={() => void startOpenFolder()}
        onCloneRepo={() => openCloneDialog()}
        onOpenProject={(projectId) => openProject(projectId)}
        onToggleStar={(id, starred) => void toggleStar(id, starred)}
        onRename={(id, name) => void renameProject(id, name)}
        onAttachFolder={(id) => {
          if (props.projects.byId(id)?.is_draft) openMoveDialog(id);
          else setFoldersPanelProjectId(id);
        }}
        onPromote={(id) => openMoveDialog(id)}
        onDelete={(id, opts) => void deleteProject(id, opts)}
        attentionRows={props.attention.state.rows}
        onOpenAttention={(row) =>
          void navigateFromSearch({
            projectId: row.project_id,
            sessionId: row.session_id,
          }).then(() => props.focusComposer())
        }
      />
    );
  }
  if (key === SURFACE_SETTINGS) {
    return (
      <SettingsView
        back={backFor("settings", "settings-back")}
        section={settingsSection()}
        generalInitialTab={generalInitialTab()}
        advancedInitialTab={advancedInitialTab()}
        appStore={props.appStore}
        settingsStore={props.settingsStore}
        costStore={props.costStore}
        projects={props.projects}
        projectDir={settingsProjectDir()}
        projectName={
          props.projects.summary(
            props.shell.state.activeProjectId ?? "",
          )?.displayName
        }
        onClose={closeSettingsNav}
        onOpenScanners={() => selectSettingsSection("scanners")}
        onOpenProjectSettings={
          props.shell.state.activeProjectId ? openContextSection : undefined
        }
        onOpenProjectTrust={
          props.shell.state.activeProjectId
            ? () => selectContextSection("trust")
            : undefined
        }
        onSecurityScannersFeatureChange={setSecurityScannersFeature}
      />
    );
  }
  if (key.startsWith("chats:")) {
    const projectId = key.slice("chats:".length);
    if (!projectId) return null;
    return (
      <ProjectChatsView
        projectId={projectId}
        appStore={props.appStore}
        back={backFor("chats", "chats-back")}
        attention={attentionIndex()}
        onOpenSession={(sessionId) =>
          void navigateFromSearch({ projectId, sessionId })
        }
        onSetArchived={(row, archived) =>
          setSessionArchived(
            sessionRetirementDeps(),
            { projectId, sessionId: row.id, title: row.title },
            archived,
          )
        }
        onSetPinned={(row, pinned) =>
          setSessionPinned(
            sessionRetirementDeps(),
            { projectId, sessionId: row.id, title: row.title },
            pinned,
          )
        }
        onDeleteSession={(row, opts) => {
          const target = {
            projectId,
            sessionId: row.id,
            title: row.title,
          };
          return opts
            ? deleteSession(sessionRetirementDeps(), target, opts)
            : deleteSession(sessionRetirementDeps(), target);
        }}
        onOpenRunning={() => openStageWithPlacement("running", "routed")}
      />
    );
  }
  if (key.startsWith("project-config:")) {
    const projectId = key.slice("project-config:".length);
    if (!projectId) return null;
    const configProjectDir = () => {
      if (props.shell.state.activeProjectId === projectId) return settingsProjectDir();
      const configProject = props.projects.byId(projectId);
      return (
        configProject?.roots.find((r) => r.is_primary)?.path ||
        configProject?.roots[0]?.path ||
        undefined
      );
    };
    return (
      <ProjectContextView
        back={backFor("context", "context-back")}
        section={contextSection()}
        onSectionChange={selectContextSection}
        projectId={projectId}
        sessionId={activeChat()?.projectId === projectId ? activeChat()?.sessionId : undefined}
        projectDir={configProjectDir()}
        appStore={props.appStore}
        settingsStore={props.settingsStore}
        projects={props.projects}
        onClose={closeSettingsNav}
        onOpenDeviceTrust={openProjectTrustSettings}
        onOpenExtensionsSettings={openExtensionsSettings}
        onOpenDeviceSettings={(section) => openSettings(section)}
      />
    );
  }
  const identity = parseStageSurfaceKey(key);
  if (!identity || !(CONTEXT_NAV_CATALOG as readonly string[]).includes(identity.stage)) {
    return null;
  }
  const id = identity.stage as ContextNavItemId;
  if (id === CONTEXT_NAV_ITEM_ID.FILES) {
    return (
      <div class="den-resident-stage-content" data-boot="ready">
        <ProjectStage stage={id} projectId={identity.projectId} />
      </div>
    );
  }
  return <ProjectStage stage={id} projectId={identity.projectId} />;
}
