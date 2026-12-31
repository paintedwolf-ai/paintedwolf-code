import type { LycaonClient } from "../../api/client.ts";
import type {
  ProjectBackgroundProcess,
  ProjectRemovalAssessment,
  ProjectRemovalProgress,
} from "../../api/types.ts";
import type { ConfirmDestructivePresenter } from "../../platform/interaction/confirm-dialog.ts";
import { CLIENT_NOTICES } from "../../notices/client-notices.generated.ts";
import { clientNoticeError } from "../../notices/client-notices.ts";
import type { NoticeInput } from "../../notices/notice-model.ts";
import { API_ERROR_CODE, MANAGED_FILES_STATE, PROJECT_REMOVAL_CHECK_STATE } from "../../api/vocab.generated.ts";
import { createRemovalOperation, type CancelRemoval, type RemovalClient, type RemovalTiming } from "./removal-operation.ts";
import { removalQuestion } from "./removal-question.ts";

type ProjectRemovalClient = RemovalClient & Pick<LycaonClient, "assessProjectRemoval">;

export type ProjectRemovalOptions = {
  confirmed?: boolean;
};

export function createProjectRemoval(options: RemovalTiming & {
  client: () => ProjectRemovalClient | null;
  confirm: ConfirmDestructivePresenter;
  review: (
    assessment: ProjectRemovalAssessment | null,
    projectId: string,
    backgroundProcesses?: readonly ProjectBackgroundProcess[],
  ) => Promise<string[] | null>;
  prepare: (projectId: string) => Promise<void>;
  retire: (projectId: string) => Promise<void>;
  report: (error: unknown) => void;
  notify: (notice: NoticeInput) => void;
  extensionsChanged: () => void;
  progress?: (projectId: string, progress: ProjectRemovalProgress | null, cancel?: CancelRemoval) => void;
}) {
  const active = new Map<string, Promise<void>>();
  const removeProject = createRemovalOperation(options);

  const review = async (
    client: ProjectRemovalClient,
    projectId: string,
    opts?: ProjectRemovalOptions,
  ) => {
    let assessment: ProjectRemovalAssessment | null = null;
    try {
      assessment = await client.assessProjectRemoval(projectId);
    } catch {
      // Deletion can proceed while keeping extensions.
    }
    const shownBackground = assessment?.background_processes ?? [];
    const mayStopCommands = shownBackground.length > 0 ||
      assessment?.background_processes_state === PROJECT_REMOVAL_CHECK_STATE.UNKNOWN;
    const skipReview = Boolean(
      opts?.confirmed && assessment && assessment.extensions.length === 0 && !mayStopCommands,
    );
    const selected = skipReview
      ? []
      : shownBackground.length > 0
        ? await options.review(assessment, projectId, shownBackground)
        : await options.review(assessment, projectId);
    if (selected === null) throw new RemovalCancelled();
    return { selected, token: assessment?.assessment_token ?? "" };
  };

  const remove = async (
    projectId: string,
    opts?: ProjectRemovalOptions,
  ): Promise<void> => {
    const client = options.client();
    if (!client) {
      options.report(clientNoticeError("offline"));
      return;
    }
    try {
      const result = await removeProject(client, {
        projectId,
        target: { kind: "project" },
        begin: async () => {
          await options.prepare(projectId);
          const reviewed = await review(client, projectId, opts);
          return {
            assessment_token: reviewed.token,
            remove_extensions: reviewed.selected,
            force: false,
          };
        },
        question: (result, kept) => removalQuestion("project", result, kept),
        progress: (progress, cancel) => options.progress?.(projectId, progress, ...(cancel === undefined ? [] : [cancel])),
        unconfirmed: "project_removal_unconfirmed",
      });
      if (!result) return;
      const cleanupRefreshesExtensions = {
        not_requested: false,
        removed: true,
        retained: false,
        failed: true,
        interrupted: true,
      } as const satisfies Record<typeof result.cleanup_state, boolean>;
      if (cleanupRefreshesExtensions[result.cleanup_state]) {
        options.extensionsChanged();
      }
      if (result.project_state === "deleted") {
        try {
          await options.retire(projectId);
        } catch (error) {
          options.report(error);
        }
      }
      const managedFilesMessage = result.managed_files_state === MANAGED_FILES_STATE.PENDING && result.project_state === "deleted"
        ? "The project was removed. Cleanup of its managed files is pending."
        : result.managed_files_state === MANAGED_FILES_STATE.RETAINED && result.project_state === "deleted"
          ? "The project was removed. Its managed files could not be identified for cleanup."
          : "";
      if (result.failure_code === API_ERROR_CODE.PROJECT_REMOVAL_CANCELED) {
        options.notify({
          code: "project_removal_canceled",
          title: "Project deletion canceled",
          message: result.reason || "Project deletion was canceled.",
          severity: "info",
        });
      } else if (result.reason || managedFilesMessage || result.project_state !== "deleted") {
        const copy = CLIENT_NOTICES.project_removal_incomplete;
        options.notify({
          code: "project_removal_incomplete",
          title: copy.title,
          message: [result.reason, managedFilesMessage].filter(Boolean).join(" ") || copy.message,
          severity: result.project_state === "deleted" ? "warning" : "error",
        });
      }
    } catch (error) {
      if (!(error instanceof RemovalCancelled)) options.report(error);
    } finally {
      options.progress?.(projectId, null);
    }
  };

  let queue = Promise.resolve();
  return (projectId: string, opts?: ProjectRemovalOptions): Promise<void> => {
    const existing = active.get(projectId);
    if (existing) return existing;
    const task = queue.then(() => remove(projectId, opts)).finally(() => active.delete(projectId));
    active.set(projectId, task);
    queue = task.catch(() => undefined);
    return task;
  };
}

class RemovalCancelled extends Error {}
