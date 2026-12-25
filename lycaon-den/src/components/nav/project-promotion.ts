import type { Project, ProjectPromotion } from "../../api/types.ts";

type PromotionStop = NonNullable<ProjectPromotion["recovery_code"]>;
type PromotionWait = NonNullable<ProjectPromotion["waiting_for"]>;

/** Each reason stays true before and after the project's folder is in use. */
const PROMOTION_STOP_COPY = {
  draft_changed: "The files in the draft folder changed during the save.",
  destination_not_empty: "The chosen folder is no longer empty.",
  cleanup_failed:
    "The old draft folder could not be removed. If Retry does not help, make sure your files are in the project's folder, delete the old draft folder, then retry.",
  step_failed: "The save could not be finished.",
  store_failed: "The project's records could not be updated.",
} as const satisfies Record<PromotionStop, string>;

const PROMOTION_WAIT_COPY = {
  chat: "Waiting for the running chat to finish before saving.",
  worker: "Waiting for a worker to finish before saving.",
  changes: "Waiting for a worker's changes to be applied or discarded before saving.",
  command: "Waiting for a running command to end before saving.",
  in_use: "Waiting for the project to be free before saving.",
} as const satisfies Record<PromotionWait, string>;

/** After commit only the old draft folder is left to remove. */
const PROMOTION_CLEANUP_WAIT_COPY = "The old draft folder is removed once the project is free.";

export const PROMOTION_COPY = {
  saving: "Saving to folder…",
  saved: "This project is saved.",
  leftover: (path: string) => `Check the old draft folder for files you want to keep: ${path}`,
  openLeftover: (fileManager: string) => `Reveal in ${fileManager}`,
} as const;

/** The project still works in its draft folder; the chosen folder is not in use yet. */
export function promotionPending(project: Pick<Project, "promotion"> | null | undefined): boolean {
  return project?.promotion != null && project.promotion.phase !== "committed";
}

export type PromotionStatusView =
  | { kind: "saving"; text: string }
  | { kind: "waiting"; text: string; canCancel: boolean }
  | { kind: "stopped"; text: string; canCancel: boolean };

/** What the project says about its save, or null when there is nothing to say. */
export function promotionStatusView(promotion: ProjectPromotion | null | undefined): PromotionStatusView | null {
  if (!promotion) return null;
  const committed = promotion.phase === "committed";
  if (promotion.waiting_for) {
    const text = committed
      ? `${PROMOTION_COPY.saved} ${PROMOTION_CLEANUP_WAIT_COPY}`
      : PROMOTION_WAIT_COPY[promotion.waiting_for];
    return { kind: "waiting", text, canCancel: !committed };
  }
  if (promotion.recovery_code) {
    const reason = PROMOTION_STOP_COPY[promotion.recovery_code];
    return { kind: "stopped", text: committed ? `${PROMOTION_COPY.saved} ${reason}` : reason, canCancel: !committed };
  }
  return committed ? null : { kind: "saving", text: PROMOTION_COPY.saving };
}
