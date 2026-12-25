import type { ProjectRemovalResult } from "../../api/types.ts";
import type { ConfirmDestructiveRequest } from "../../platform/interaction/confirm-dialog.ts";
import { formatBackgroundCommandWithChat, type RunningCommandSummary } from "../../session/confirm-chat-delete.ts";
import { CLIENT_NOTICES } from "../../notices/client-notices.generated.ts";
import type { NoticeInput } from "../../notices/notice-model.ts";

type RemovalWork = Pick<ProjectRemovalResult, "documents" | "sessions" | "workers" | "overlays" | "failed_overlays" | "canceled_overlays" | "merged_files">;

const NAMED_FILES = 10;

const SUBJECTS = {
  folder: { title: "Remove folder", force: "Remove anyway", commands: "bound to this folder" },
  project: { title: "Delete project", force: "Delete anyway", commands: "in this project" },
} as const;

/** Says which files an interrupted merge was changing, or nothing when there are none. */
function mergedFilesSentence(files: readonly string[] | undefined): string {
  if (!files?.length) return "";
  const more = files.length - NAMED_FILES;
  const named = files.slice(0, NAMED_FILES).join(", ") + (more > 0 ? `, and ${more} more` : "");
  return `An interrupted merge was changing files that cannot be restored. They stay as they are now: ${named}.`;
}

/** Reports changed files that no question of the same removal has named. */
export function mergedFilesNotice(files: readonly string[] | undefined, told: ReadonlySet<string>): NoticeInput | null {
  const message = mergedFilesSentence(files?.filter((file) => !told.has(file)));
  return message
    ? { code: "removal_left_merged_files", title: CLIENT_NOTICES.removal_left_merged_files.title, message, severity: "warning" }
    : null;
}

const counted = (count: number, label: string) => `${count} ${label}${count === 1 ? "" : "s"}`;

/** Counts unmerged results and says which a failed or stopped worker left. */
function unmergedResults(work: RemovalWork): string {
  const ended = [
    { count: work.failed_overlays ?? 0, source: "from failed work" },
    { count: work.canceled_overlays ?? 0, source: "from stopped work" },
  ].filter(({ count }) => count > 0);
  const only = ended.find(({ count }) => count === work.overlays);
  if (only) return `${counted(work.overlays, "unmerged result")} ${only.source}`;
  const endings = ended.map(({ count, source }) => `${count} ${source}`);
  const total = counted(work.overlays, "unmerged worker result");
  return endings.length > 0 ? `${total} (${endings.join(", ")})` : total;
}

/** Names the work a removal would end, or what an earlier attempt left. */
function removalWorkSummary(subject: keyof typeof SUBJECTS, work: RemovalWork, commands: number, kept: boolean): string {
  const running = ([
    [work.sessions, counted(work.sessions, "active turn")],
    [work.workers, counted(work.workers, "worker")],
    [work.overlays, unmergedResults(work)],
    [commands, counted(commands, "background command")],
  ] as const)
    .filter(([count]) => count > 0)
    .map(([, named]) => named);
  const files = work.documents > 0 ? [counted(work.documents, "open or unsaved file")] : [];
  const merged = mergedFilesSentence(work.merged_files);
  const loss = "Any edits made before removal completes may also be lost. This cannot be undone.";
  const sentences = kept
    ? [
        running.length > 0
          ? `The ${subject} was not removed, because this could not be stopped or discarded: ${running.join(", ")}.`
          : `The ${subject} was not removed.`,
        merged,
        files.length > 0 ? `You can try again, which also discards ${files.join("")}.` : "You can try again.",
        loss,
      ]
    : [
        `${[...files, ...running].join(", ") || "In-flight project work"} will be discarded or stopped.`,
        merged,
        loss,
      ];
  return sentences.filter(Boolean).join(" ");
}

/** Asks about the work that keeps a folder or project; `kept` follows a forced attempt. */
export function removalQuestion(
  subject: keyof typeof SUBJECTS,
  work: RemovalWork,
  commands: readonly RunningCommandSummary[],
  kept: boolean,
): ConfirmDestructiveRequest {
  const { title, force, commands: place } = SUBJECTS[subject];
  const lines = [removalWorkSummary(subject, work, commands.length, kept)];
  if (commands.length > 0) {
    lines.push(
      `${counted(commands.length, "background command")} ${place} will stop:`,
      ...commands.map((command) => `• ${formatBackgroundCommandWithChat(command)}`),
    );
  }
  return { title, message: lines.join("\n"), okLabel: kept ? "Try again" : force };
}
