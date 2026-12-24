import { createEffect, createRoot } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { CLIENT_NOTICES } from "../../notices/client-notices.generated.ts";
import { projectScope } from "../../notices/notice-scope.ts";
import type { NoticeStore } from "../../notices/notice-store.ts";

/** Names the files the host kept in a project when that project opens. */
export function mountKeptFileNotices(options: {
  notices: NoticeStore;
  activeProjectId: () => string | null | undefined;
  getClient: () => Pick<LycaonClient, "getSourceWorkspace"> | null;
}): () => void {
  return createRoot((dispose) => {
    createEffect(() => ({
      projectId: options.activeProjectId()?.trim(),
      client: options.getClient(),
    }), ({ projectId, client }) => {
      if (!projectId || !client) return;
      let current = true;
      const scope = projectScope(projectId);
      void client.getSourceWorkspace(projectId).then(({ kept_files: kept }) => {
        if (!current) return;
        if (!kept?.length) {
          options.notices.withdraw("file_kept", scope);
          return;
        }
        const copy = CLIENT_NOTICES.file_kept;
        options.notices.publish({
          code: "file_kept",
          severity: "warning",
          title: copy.title,
          message: kept.map((file) =>
            copy.message.replace("{path}", () => file.path).replace("{target}", () => file.target_path)
          ).join("\n"),
        }, scope);
        // The Files stage reports a workspace that cannot be read.
      }, () => undefined);
      return () => {
        current = false;
      };
    });
    return dispose;
  });
}
