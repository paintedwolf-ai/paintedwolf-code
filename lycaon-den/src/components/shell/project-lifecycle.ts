import { withdrawNotice } from "../../notices/notice-store.ts";
import { CLIENT_NOTICES } from "../../notices/client-notices.generated.ts";
import { clientNoticeError } from "../../notices/client-notices.ts";
import { type ShellProps } from "./shell-scope.ts";
import { createProjectRemovalReview } from "./ProjectRemovalDialog.tsx";
import { createProjectRemoval } from "./project-removal.ts";
import { createRemovalOperation } from "./removal-operation.ts";
import { removalQuestion } from "./removal-question.ts";
import { createSignal } from "solid-js";
import { invalidateContributionFrame } from "../../contributions/contribution-store.ts";
import { forgetProjectThumbnail } from "../../home/thumbnail-store.ts";
import { APP_SCOPE } from "../../notices/notice-scope.ts";
import { getEntityRetire, getLycaonClient, noticeReporterFor } from "../../platform/connection/app-connection.ts";
import { confirmDestructive } from "../../platform/interaction/confirm-dialog.ts";
import { prepareFilesRootDetach, dropFilesBuffersForRoot } from "../../files/documents/project-files-buffer-lifecycle.ts";
import { type Project } from "../../api/types.ts";
import { LycaonApiError } from "../../api/http.ts";
import { pickProjectFolder } from "../../platform/files/folder.ts";
import { type createProjectsStore } from "../../store/projects-store.ts";

export function createProjectLifecycle(options: {
  projects: Pick<ReturnType<typeof createProjectsStore>, "byId" | "upsert" | "applyPatch" | "refreshProject">;
  activeProjectId: () => string | null | undefined;
  activeProject: () => Project | null | undefined;
  report: (projectId: string, error: unknown) => void;
  onOpenRunning?: (projectId: string) => void;
}) {
  const [moveTarget, setMoveTarget] = createSignal<string | null>(null);
  const [moveBusy, setMoveBusy] = createSignal(false);
  const [moveError, setMoveError] = createSignal<string | null>(null);
  const patchProjectRow = async (
    projectId: string,
    patch: { starred: boolean } | { name: string },
  ) => {
    const client = getLycaonClient();
    if (!client) return;
    try {
      await options.projects.applyPatch(projectId, patch, () =>
        client.updateProject(projectId, patch),
      );
    } catch (err) {
      options.report(projectId, err);
    }
  };

  const toggleStar = (projectId: string, starred: boolean) =>
    patchProjectRow(projectId, { starred });

  const renameProject = (projectId: string, name: string) =>
    patchProjectRow(projectId, { name });

  const dialogError = (err: unknown): string => {
    if (err instanceof LycaonApiError) {
      const parts = [err.message.trim(), err.suggestedAction?.trim()].filter(Boolean);
      if (parts.length > 0) return parts.join(" ");
    }
    return err instanceof Error && err.message.trim() ? err.message : "Something went wrong.";
  };

  const openMoveDialog = (projectId: string) => {
    setMoveError(null);
    setMoveTarget(projectId);
  };

  const submitMove = async (args: { rootPath: string; initGit: boolean }) => {
    const projectId = moveTarget();
    const client = getLycaonClient();
    if (!projectId || !client) return;
    setMoveBusy(true);
    setMoveError(null);
    try {
      const updated = await client.promoteProject(projectId, {
        root_path: args.rootPath,
        init_git: args.initGit,
      });
      options.projects.upsert(updated);
      setMoveTarget(null);
    } catch (err) {
      setMoveError(dialogError(err));
    } finally {
      setMoveBusy(false);
    }
  };

  const activeProjectRoots = () => options.activeProject()?.roots ?? [];

  const retryActiveProjectPromotion = async () => {
    const current = options.activeProject();
    const promotion = current?.promotion;
    const client = getLycaonClient();
    if (!current || !promotion || !client) return;
    try {
      const updated = await client.promoteProject(current.id, {
        root_path: promotion.destination_path,
        init_git: promotion.init_git,
        promotion_id: promotion.promotion_id,
      });
      options.projects.upsert(updated);
    } catch (err) {
      options.report(current.id, err);
    }
  };

  const cancelActiveProjectPromotion = async () => {
    const current = options.activeProject();
    const client = getLycaonClient();
    if (!current?.promotion || !client) return;
    try {
      await client.cancelProjectPromotion(current.id);
    } catch (err) {
      options.report(current.id, err);
      return;
    }
    await options.projects.refreshProject(current.id).catch(() => undefined);
  };

  let projectRootMutation = Promise.resolve();
  const mutateProjectRoots = async <T>(operation: () => Promise<T>) => {
    const pending = projectRootMutation.then(operation, operation);
    projectRootMutation = pending.then(
      () => undefined,
      () => undefined,
    );
    return pending;
  };

  const addFolderToActiveProject = async () => {
    const projectId = options.activeProjectId();
    const client = getLycaonClient();
    if (!projectId) return;
    if (!client) {
      options.report(projectId,
        new Error("Can't add a folder while the app is reconnecting."),
      );
      return;
    }
    try {
      const path = await pickProjectFolder();
      if (!path) return;
      const updated = await mutateProjectRoots(() =>
        client.attachProjectRoot(projectId, { path }),
      );
      options.projects.upsert(updated);
    } catch (err) {
      options.report(projectId, err);
    }
  };

  const detachFolderFromActiveProject = async (rootId: string) => {
    const projectId = options.activeProjectId();
    const client = getLycaonClient();
    if (!projectId || !client) return;
    const root = options.projects
      .byId(projectId)
      ?.roots.find((candidate) => candidate.id === rootId);
    if (
      !(await confirmDestructive({
        title: "Remove folder",
        message: `Remove ${root?.label ?? "this folder"} from the project? Files on disk are not deleted.`,
        okLabel: "Remove folder",
      }))
    ) {
      return;
    }
    try {
      await detachProjectRoot(projectId, rootId);
    } catch (err) {
      options.report(projectId, err);
    }
  };

  const removeFolder = createRemovalOperation({
    confirm: confirmDestructive,
    exclusive: mutateProjectRoots,
    notify: (notice) => noticeReporterFor(APP_SCOPE).publish(notice),
    report: (error) => noticeReporterFor(APP_SCOPE).reportError(error),
  });

  async function detachProjectRoot(projectId: string, rootId: string) {
    const client = getLycaonClient();
    if (!client) return;
    await prepareFilesRootDetach(projectId, rootId);
    const result = await removeFolder(client, {
      projectId,
      target: { kind: "folder", rootId },
      begin: async () => ({ assessment_token: "", remove_extensions: [], force: false }),
      question: (result, kept) => ({
        ...removalQuestion("folder", result, kept),
        onOpenRunning: result.background_processes?.length && options.onOpenRunning ? () => options.onOpenRunning?.(projectId) : undefined,
      }),
      unconfirmed: "folder_removal_unconfirmed",
    });
    if (!result) return;
    if (result.root_state === "unknown") throw clientNoticeError("folder_removal_unconfirmed");
    if (result.root_state !== "removed") {
      throw new LycaonApiError(result.reason, undefined, result.failure_code as LycaonApiError["code"], {
        title: CLIENT_NOTICES.folder_removal_incomplete.title,
      });
    }
    dropFilesBuffersForRoot(projectId, rootId);
    // The host's project event brings the same row when this read fails.
    const project = await client.getProject(projectId).catch(() => null);
    if (project) options.projects.upsert(project);
  }

  return {
    toggleStar, renameProject, dialogError, moveTarget, setMoveTarget, moveBusy,
    moveError, setMoveError, openMoveDialog, submitMove, activeProjectRoots,
    retryActiveProjectPromotion, cancelActiveProjectPromotion, addFolderToActiveProject,
    detachFolderFromActiveProject, detachProjectRoot,
  };
}

export function createWorkspaceProjectRemoval(
  props: Pick<ShellProps, "projects" | "shell" | "recents">,
  onOpenRunning?: (projectId: string) => void,
) {
  const projectRemovalReview = createProjectRemovalReview();
  const deleteProject = createProjectRemoval({
    review: (assessment, projectId, backgroundProcesses) =>
      projectRemovalReview.show(
        assessment,
        props.projects.summary(projectId)?.displayName ?? "this project",
        onOpenRunning ? () => onOpenRunning(projectId) : undefined,
        backgroundProcesses,
      ),
    client: getLycaonClient,
    confirm: confirmDestructive,
    prepare: async (projectId) => {
      const roots = props.projects.byId(projectId)?.roots ?? [];
      await Promise.all(roots.map((root) => prepareFilesRootDetach(projectId, root.id)));
    },
    retire: async (projectId) => {
      getEntityRetire()?.project(projectId);
      props.projects.drop(projectId);
      forgetProjectThumbnail(projectId);
      if (props.shell.state.activeProjectId === projectId) props.shell.clearToHome();
      await props.recents.removeRecentsForProject(projectId);
    },
    report: (error) => noticeReporterFor(APP_SCOPE).reportError(error),
    notify: (notice) => noticeReporterFor(APP_SCOPE).publish(notice),
    progress: (projectId, progress, cancel) => {
      if (!progress) {
        withdrawNotice("project_removal_running");
        return;
      }
      const phase =
        cancel === null && progress.phase === "preparing"
          ? "Cancelling"
          : {
              preparing: "Preparing deletion",
              chats: `Deleting chats: ${progress.completed} of ${progress.total} complete`,
              project_data: "Deleting project data",
              files: "Removing managed project files",
              extensions: "Removing selected extensions",
            }[progress.phase];
      noticeReporterFor(APP_SCOPE).publish({
        code: "project_removal_running",
        title: CLIENT_NOTICES.project_removal_running.title,
        message: `${props.projects.summary(projectId)?.displayName ?? "Project"}: ${phase}. You can keep using other projects.`,
        severity: "info",
        interaction:
          typeof cancel === "function"
            ? {
                actions: [
                  {
                    id: "cancel-project-removal",
                    label: "Cancel deletion",
                    variant: "secondary",
                    dismiss: false,
                    run: () => {
                      void cancel();
                    },
                  },
                ],
              }
            : undefined,
      });
    },
    extensionsChanged: () => { void invalidateContributionFrame(); },
  });

  return { projectRemovalReview, deleteProject };
}
