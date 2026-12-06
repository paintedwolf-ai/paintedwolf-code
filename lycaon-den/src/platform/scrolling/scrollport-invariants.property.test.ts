// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import {
  createRng,
  findI1Violations,
  findI2ViolationsForCloses,
  findI2ViolationsForDisclosures,
  findI4ViolationsForCloses,
  runScrollportSequence,
  type StartPosition,
} from "./scrollport-invariants-harness.ts";

const START_POSITIONS: readonly StartPosition[] = ["tail", "near-tail", "mid-history"];
const REDUCED_MOTION_MODES: readonly boolean[] = [false, true];
const SEEDS_PER_CONFIGURATION = 15;

describe("ScrollportMotion systemic invariants (CB02: I2 and I4 for closes)", () => {
  for (const start of START_POSITIONS) {
    for (const reducedMotion of REDUCED_MOTION_MODES) {
      it(`holds I2 and I4 across generated sequences (start=${start}, reducedMotion=${reducedMotion})`, () => {
        const i2Violations: string[] = [];
        const i4Violations: string[] = [];
        let observedCloses = 0;
        let checkedCloses = 0;

        for (let i = 0; i < SEEDS_PER_CONFIGURATION; i += 1) {
          const seed = 0xc0b2 + START_POSITIONS.indexOf(start) * 1000 + (reducedMotion ? 500 : 0) + i;
          const result = runScrollportSequence({
            seed,
            start,
            reducedMotion,
            steps: 28,
          });
          observedCloses += result.closes.length;
          checkedCloses += result.closes.filter((c) => !c.disruptedByExternalChange).length;
          i2Violations.push(...findI2ViolationsForCloses(result));
          i4Violations.push(...findI4ViolationsForCloses(result));
        }

        expect(observedCloses).toBeGreaterThan(0);
        expect(checkedCloses).toBeGreaterThan(0);
        expect(i2Violations).toEqual([]);
        expect(i4Violations).toEqual([]);
      });
    }
  }

  for (const start of START_POSITIONS) {
    for (const reducedMotion of REDUCED_MOTION_MODES) {
      it(`holds I2 and I4 for every close in disclosure-only sequences (start=${start}, reducedMotion=${reducedMotion})`, () => {
        const i2Violations: string[] = [];
        const i4Violations: string[] = [];
        let checkedCloses = 0;

        for (let i = 0; i < SEEDS_PER_CONFIGURATION; i += 1) {
          const seed = 0xd0b2 + START_POSITIONS.indexOf(start) * 1000 + (reducedMotion ? 500 : 0) + i;
          const result = runScrollportSequence({
            seed,
            start,
            reducedMotion,
            steps: 24,
            allowedActions: ["open", "close", "reverse", "second-click"],
          });
          checkedCloses += result.closes.filter((c) => !c.disruptedByExternalChange).length;
          i2Violations.push(...findI2ViolationsForCloses(result));
          i4Violations.push(...findI4ViolationsForCloses(result));
        }

        expect(checkedCloses).toBeGreaterThan(0);
        expect(i2Violations).toEqual([]);
        expect(i4Violations).toEqual([]);
      });
    }
  }
});

describe("ScrollportMotion systemic invariants (CB03: I3 held range lease and I7 transient invariance)", () => {
  for (const start of START_POSITIONS) {
    for (const reducedMotion of REDUCED_MOTION_MODES) {
      it(`holds I3 across generated sequences (start=${start}, reducedMotion=${reducedMotion})`, () => {
        const i3Violations: string[] = [];
        let leaseObservations = 0;

        for (let i = 0; i < SEEDS_PER_CONFIGURATION; i += 1) {
          const seed = 0xc0b3 + START_POSITIONS.indexOf(start) * 1000 + (reducedMotion ? 500 : 0) + i;
          const result = runScrollportSequence({
            seed,
            start,
            reducedMotion,
            steps: 28,
          });
          leaseObservations += result.leaseObservations;
          i3Violations.push(...result.i3Violations);
        }

        if (start !== "mid-history") {
          expect(leaseObservations).toBeGreaterThan(0);
        }
        expect(i3Violations).toEqual([]);
      });
    }
  }

  for (const start of START_POSITIONS) {
    for (const reducedMotion of REDUCED_MOTION_MODES) {
      it(`holds I7 for random 1-3 frame transients injected during motions (start=${start}, reducedMotion=${reducedMotion})`, () => {
        const i7Violations: string[] = [];

        for (let i = 0; i < SEEDS_PER_CONFIGURATION; i += 1) {
          const seed = 0xd0b3 + START_POSITIONS.indexOf(start) * 1000 + (reducedMotion ? 500 : 0) + i;
          const rng = createRng(seed ^ 0x71a5);
          const steps = 18;
          // Inject a random-size (25..140 px), 1..3 frame transient on a random row at a random frame.
          // For tail-pinned closes, both positive and negative transients on any row leave the final offset
          // identical; for unpinned mid-history/near-tail motions, perturb rows below the pressed header
          // with positive transients (matching the real +69 px transient class without shifting the press anchor
          // before a click).
          const injectFrame = 2 + Math.floor(rng() * (steps - 5));
          const rowIndex = start === "tail" ? Math.floor(rng() * 12) : 11;
          const sign = start === "tail" ? (rng() < 0.5 ? -1 : 1) : 1;
          const delta = sign * (25 + Math.floor(rng() * 115));
          const durationFrames = 1 + Math.floor(rng() * 3);

          const allowedActions = start === "tail"
            ? (["close", "second-click"] as const)
            : (["open", "close", "reverse", "second-click"] as const);
          const baseline = runScrollportSequence({
            seed,
            start,
            reducedMotion,
            steps,
            allowedActions,
            injectedTransient: start === "tail"
              ? undefined
              : {
                  frame: injectFrame,
                  rowIndex,
                  delta: 0,
                  durationFrames,
                },
            settleAtEnd: true,
          });
          const withTransient = runScrollportSequence({
            seed,
            start,
            reducedMotion,
            steps,
            allowedActions,
            injectedTransient: {
              frame: injectFrame,
              rowIndex,
              delta,
              durationFrames,
            },
            settleAtEnd: true,
          });

          if (Math.abs(withTransient.finalOffset - baseline.finalOffset) > 1) {
            i7Violations.push(
              `seed=${seed} start=${start} reduced=${reducedMotion} ` +
                `transient(f=${injectFrame},row=${rowIndex},delta=${delta},dur=${durationFrames}): ` +
                `finalOffset=${withTransient.finalOffset} !== baseline=${baseline.finalOffset}`,
            );
          }
        }

        expect(i7Violations).toEqual([]);
      });
    }
  }
});

describe("ScrollportMotion single layout correction per frame (I1 single write, I2 no disclosure reversal, I6 clamp-independent correction)", () => {
  for (const start of START_POSITIONS) {
    for (const reducedMotion of REDUCED_MOTION_MODES) {
      it(`holds I1 (at most one application write per frame), I2 (no reversal during one disclosure motion), and I6 (no layout correction from a same-frame clamp) (start=${start}, reducedMotion=${reducedMotion})`, () => {
        const i1Violations: string[] = [];
        const i2Violations: string[] = [];
        const i6Violations: string[] = [];
        let checkedDisclosures = 0;
        let clampObservations = 0;

        for (let i = 0; i < SEEDS_PER_CONFIGURATION; i += 1) {
          const seed = 0xc0b4 + START_POSITIONS.indexOf(start) * 1000 + (reducedMotion ? 500 : 0) + i;
          const result = runScrollportSequence({
            seed,
            start,
            reducedMotion,
            steps: 28,
          });
          checkedDisclosures += result.disclosures.filter((d) => !d.disruptedByExternalChange).length;
          clampObservations += result.i6Observations;
          i1Violations.push(...findI1Violations(result));
          i2Violations.push(...findI2ViolationsForDisclosures(result));
          i6Violations.push(...result.i6Violations);
        }

        expect(checkedDisclosures).toBeGreaterThan(0);
        if (start !== "mid-history") {
          expect(clampObservations).toBeGreaterThan(0);
        }
        expect(i1Violations).toEqual([]);
        expect(i2Violations).toEqual([]);
        expect(i6Violations).toEqual([]);
      });
    }
  }
});
