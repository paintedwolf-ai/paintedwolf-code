import type { SourceStepBriefingTarget } from "../../api/types.ts";
import type { WalkStep } from "./walk-model.ts";

/**
 * Collects the host's explanation targets across Walk pages. A group listed
 * differently by two pages crosses a page boundary, so it has no target
 * rather than a union of partial ones.
 */
export class WalkBriefingTargets {
  private readonly targets = new Map<string, SourceStepBriefingTarget>();
  private readonly split = new Set<string>();

  add(page: Record<string, SourceStepBriefingTarget> | undefined): void {
    for (const [key, target] of Object.entries(page ?? {})) {
      if (this.split.has(key)) continue;
      const held = this.targets.get(key);
      if (held && held.scope_fingerprint !== target.scope_fingerprint) {
        this.targets.delete(key);
        this.split.add(key);
        continue;
      }
      this.targets.set(key, target);
    }
  }

  resolved(): ReadonlyMap<string, SourceStepBriefingTarget> {
    return new Map(this.targets);
  }

  /**
   * Reconciles page-collected targets against the merged Walk steps. An outside
   * group that merged across a page boundary has more effects than page 1's
   * target, so its partial target and any orphaned tail keys are suppressed.
   */
  reconcile(steps: readonly WalkStep[]): ReadonlyMap<string, SourceStepBriefingTarget> {
    const stepByKey = new Map(steps.map((step) => [step.key, step]));
    const verified = new Map<string, SourceStepBriefingTarget>();
    for (const [key, target] of this.targets) {
      const step = stepByKey.get(key);
      if (!step) continue;
      if (step.kind === "outside") {
        const ids = target.effect_ids;
        if (
          !Array.isArray(ids) ||
          ids.length !== step.effects.length ||
          !ids.every((id, index) => id === step.effects[index]?.id)
        ) {
          continue;
        }
      }
      verified.set(key, target);
    }
    return verified;
  }
}
