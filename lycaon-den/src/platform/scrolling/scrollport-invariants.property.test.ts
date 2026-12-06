// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import {
  findI2ViolationsForCloses,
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
