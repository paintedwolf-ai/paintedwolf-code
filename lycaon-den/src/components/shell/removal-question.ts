import type { ProjectRemovalResult } from "../../api/types.ts";
import type { ConfirmDestructiveRequest } from "../../platform/interaction/confirm-dialog.ts";
import { formatBackgroundCommandWithChat } from "../../session/confirm-chat-delete.ts";
import { CLIENT_NOTICES } from "../../notices/client-notices.generated.ts";
import type { NoticeInput } from "../../notices/notice-model.ts";

type RemovalWork = Pick<ProjectRemovalResult, "documents" | "sessions" | "workers" | "overlays" | "failed_overlays" | "canceled_overlays" | "merged_files" | "document_paths" | "session_titles" | "unreadable_workers" | "background_processes">;

const SUBJECTS = {
  folder: {
    title: "Remove folder", force: "Remove anyway", wait: "Wait and remove", removing: "removing the folder",
    chats: "Active chats of this project that may use this folder:", commands: "bound to this folder",
  },
  project: {
    title: "Delete project", force: "Delete anyway", wait: "Wait and delete", removing: "deleting the project",
    chats: "Active chats:", commands: "in this project",
  },
} as const;

const MAX_NAMED = 5;

function named(heading: string, items: readonly string[] | undefined, count: number, limit = MAX_NAMED): string[] {
  const names = (items ?? []).map((item) => item.trim()).filter(Boolean);
  if (names.length === 0) return [];
  const shown = names.slice(0, limit);
  const remaining = Math.max(names.length, count) - shown.length;
  return [heading, ...shown.map((name) => `• ${name}`), ...(remaining > 0 ? [`• and ${remaining} more`] : [])];
}

/** Says which files an interrupted merge was changing, or nothing when there are none. */
function mergedFilesSentence(files: readonly string[] | undefined): string {
  if (!files?.length) return "";
  const names = files.map((file) => JSON.stringify(file));
  return `An interrupted merge was changing these files. They cannot be restored and will stay as they are. ${names.join(", ")}.`;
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
  const listed = [...files, ...running];
  const merged = mergedFilesSentence(work.merged_files);
  const loss = "Any edits made before removal completes may also be lost. This cannot be undone.";
  const sentences = kept
    ? [
        listed.length > 0
          ? `The ${subject} was not removed, because this still uses it: ${listed.join(", ")}.`
          : `The ${subject} was not removed.`,
        merged,
        listed.length > 0 ? "Trying again discards or stops it." : "You can try again.",
        loss,
      ]
    : [
        `${listed.join(", ")} will be discarded or stopped.`,
        merged,
        loss,
      ];
  return sentences.filter(Boolean).join(" ");
}

/** Asks about the work that keeps a folder or project; `kept` follows a forced attempt. */
export function removalQuestion(
  subject: keyof typeof SUBJECTS,
  work: RemovalWork,
  kept: boolean,
): ConfirmDestructiveRequest {
  const { title, force, wait, removing, chats, commands: place } = SUBJECTS[subject];
  const commands = work.background_processes ?? [];
  if (!kept && !work.merged_files?.length && work.documents + work.sessions + work.workers + work.overlays + commands.length === 0) {
    return {
      title,
      message: `This project is finishing background work that cannot be stopped from here. Continuing will wait for it to finish before ${removing}. You can cancel if you do not want to wait.`,
      okLabel: wait,
    };
  }
  const lines = [
    removalWorkSummary(subject, work, commands.length, kept),
    ...named("Open or unsaved files:", work.document_paths, work.documents),
    ...named(chats, work.session_titles, work.sessions),
    // Every one is named: the confirmation gives up changes that nobody could look at.
    ...named(
      "Unmerged worker results:",
      work.unreadable_workers?.map((worker) => `${worker} (its state cannot be read)`),
      work.overlays,
      work.unreadable_workers?.length,
    ),
  ];
  if (commands.length > 0) {
    lines.push(
      `${counted(commands.length, "background command")} ${place} will stop:`,
      ...commands.map((command) => `• ${formatBackgroundCommandWithChat(command)}`),
    );
  }
  return { title, message: lines.join("\n"), okLabel: kept ? "Try again" : force };
}
