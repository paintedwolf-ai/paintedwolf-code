import { isAnySessionActivityLive } from "../../chat/session/session-activity.ts";
import { APP_SCOPE, projectScope } from "../../notices/notice-scope.ts";
import { noticeReporterFor } from "../../platform/connection/app-connection.ts";
import { NotificationStack } from "../NotificationStack.tsx";
import type { ShellProps } from "./shell-scope.ts";

type NoticeScopeProps = Pick<ShellProps, "notices" | "shell" | "projects" | "appStore">;

/** Home and the chat dock share notice routing and live announcement policy. */
export function createShellNotices(props: NoticeScopeProps, openProject: (id: string) => void) {
  return {
    reportAppError: (error: unknown) => noticeReporterFor(APP_SCOPE).reportError(error),
    reportProjectError: (projectId: string, error: unknown) =>
      noticeReporterFor(projectScope(projectId)).reportError(error),
    notificationStack: () => (
      <NotificationStack
        index={props.notices.index()}
        activeProjectId={props.shell.state.activeProjectId ?? undefined}
        projectName={(projectId) => props.projects.summary(projectId)?.displayName}
        onOpenProject={openProject}
        onDismiss={(id) => props.notices.dismiss(id)}
        announceLive={!isAnySessionActivityLive(props.appStore)}
      />
    ),
  };
}
