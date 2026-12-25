import type { Project, ProjectPromotion } from "../../api/types.ts";

type PromotionStop = NonNullable<ProjectPromotion["recovery_code"]>;

/** Each reason stays true before and after the project's folder is in use. */
const PROMOTION_STOP_COPY = {
  draft_changed: "The files in the draft folder changed during the save.",
  destination_not_empty: "The chosen folder is no longer empty.",
  cleanup_failed: "The old draft folder could not be removed.",
  removal_conflict: "Another item is in the way of removing the old draft folder.",
  step_failed: "The save could not be finished.",
} as const satisfies Record<PromotionStop, string>;

export const PROMOTION_COPY = {
  saving: "Saving to folder…",
  saved: "This project is saved.",
  leftover: (path: string, pending: boolean) =>
    pending
      ? `Check the prepared copy for files you want to keep, then remove it: ${path}`
      : `Check the old draft folder for files you want to keep: ${path}`,
  openLeftover: (fileManager: string) => `Reveal in ${fileManager}`,
} as const;

/** The project still works in its draft folder; the chosen folder is not in use yet. */
export function promotionPending(project: Pick<Project, "promotion"> | null | undefined): boolean {
  return project?.promotion != null && project.promotion.phase !== "committed";
}

export type PromotionStatusView =
  | { kind: "saving"; text: string }
  | { kind: "stopped"; text: string; canCancel: boolean };

/** What the project says about its save, or null when there is nothing to say. */
export function promotionStatusView(promotion: ProjectPromotion | null | undefined): PromotionStatusView | null {
  if (!promotion) return null;
  const committed = promotion.phase === "committed";
  if (promotion.recovery_code) {
    const reason = PROMOTION_STOP_COPY[promotion.recovery_code];
    return { kind: "stopped", text: committed ? `${PROMOTION_COPY.saved} ${reason}` : reason, canCancel: !committed };
  }
  return committed ? null : { kind: "saving", text: PROMOTION_COPY.saving };
}
