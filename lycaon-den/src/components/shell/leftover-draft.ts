import { onCleanup } from "solid-js";
import type { Project } from "../../api/types.ts";
import { projectScope } from "../../notices/notice-scope.ts";
import { getLycaonClient, noticeReporterFor } from "../../platform/connection/app-connection.ts";
import { hostSharesDevice } from "../../platform/connection/host-identity.ts";
import { revealTypedPathInFileManager } from "../../platform/files/reveal-in-file-manager.ts";
import { isTauriRuntime } from "../../platform/runtime.ts";
import type { createProjectsStore } from "../../store/projects-store.ts";

type Options = {
  activeProject: () => Project | null | undefined;
  projects: Pick<ReturnType<typeof createProjectsStore>, "upsert">;
};

/** Shows a project's leftover draft folder and rereads it when the person comes back. */
export function createLeftoverDraft(options: Options) {
  const refresh = async () => {
    const project = options.activeProject();
    const client = getLycaonClient();
    if (!project?.leftover_draft_path || !client) return;
    options.projects.upsert(await client.getProject(project.id));
  };
  const onFocus = () => void refresh().catch(() => undefined);
  window.addEventListener("focus", onFocus);
  onCleanup(() => window.removeEventListener("focus", onFocus));

  const show = async (path: string) => {
    const project = options.activeProject();
    if (!project) return;
    const result = await revealTypedPathInFileManager(path);
    if (result.status === "revealed") return;
    // The folder may have gone since the project was read.
    await refresh().catch(() => undefined);
    if (options.activeProject()?.leftover_draft_path !== path) return;
    noticeReporterFor(projectScope(project.id)).reportError(new Error("The folder could not be shown."));
  };

  return {
    /** Undefined where this device cannot show the host's folders. */
    showLeftoverDraft: () =>
      isTauriRuntime() && hostSharesDevice() ? (path: string) => void show(path) : undefined,
  };
}
