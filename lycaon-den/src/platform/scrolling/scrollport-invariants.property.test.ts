// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import {
  findI2ViolationsForCloses,
  findI4ViolationsForCloses,
  runScrollportSequence,
  summarizeCloseCoverage,
  type InvariantRunResult,
  type StartPosition,
} from "./scrollport-invariants-test-harness.ts";

const START_POSITIONS: readonly StartPosition[] = ["tail", "near-tail", "mid-history"];
const REDUCED_MOTION_MODES: readonly boolean[] = [false, true];
const SEEDS_PER_CONFIGURATION = 15;

describe("ScrollportMotion invariants for disclosure closes", () => {
  for (const start of START_POSITIONS) {
    for (const reducedMotion of REDUCED_MOTION_MODES) {
      it(`holds monotonic offset (I2) and tail settle (I4) across mixed sequences (start=${start}, reducedMotion=${reducedMotion})`, async () => {
        const results: InvariantRunResult[] = [];
        const i2Violations: string[] = [];
        const i4Violations: string[] = [];

        for (let i = 0; i < SEEDS_PER_CONFIGURATION; i += 1) {
          const seed = 0xc0b2 + START_POSITIONS.indexOf(start) * 1000 + (reducedMotion ? 500 : 0) + i;
          const result = await runScrollportSequence({
            seed,
            start,
            reducedMotion,
            steps: 28,
          });
          results.push(result);
          i2Violations.push(...findI2ViolationsForCloses(result));
          i4Violations.push(...findI4ViolationsForCloses(result));
        }

        const coverage = summarizeCloseCoverage(results);
        expect(coverage.generated).toBeGreaterThan(0);
        expect(coverage.i2Checked).toBeGreaterThan(0);
        expect(coverage.i4Checked).toBeGreaterThan(0);
        expect(i2Violations).toEqual([]);
        expect(i4Violations).toEqual([]);
      });
    }
  }

  for (const start of START_POSITIONS) {
    for (const reducedMotion of REDUCED_MOTION_MODES) {
      it(`holds monotonic offset (I2) and tail settle (I4) in disclosure-only sequences (start=${start}, reducedMotion=${reducedMotion})`, async () => {
        const results: InvariantRunResult[] = [];
        const i2Violations: string[] = [];
        const i4Violations: string[] = [];

        for (let i = 0; i < SEEDS_PER_CONFIGURATION; i += 1) {
          const seed = 0xd0b2 + START_POSITIONS.indexOf(start) * 1000 + (reducedMotion ? 500 : 0) + i;
          const result = await runScrollportSequence({
            seed,
            start,
            reducedMotion,
            steps: 24,
            allowedActions: ["open", "close", "reverse", "second-click"],
          });
          results.push(result);
          i2Violations.push(...findI2ViolationsForCloses(result));
          i4Violations.push(...findI4ViolationsForCloses(result));
        }

        const coverage = summarizeCloseCoverage(results);
        expect(coverage.generated).toBeGreaterThan(0);
        expect(coverage.i2Checked).toBeGreaterThan(0);
        expect(coverage.i4Checked).toBeGreaterThan(0);
        expect(i2Violations).toEqual([]);
        expect(i4Violations).toEqual([]);
      });
    }
  }
});
