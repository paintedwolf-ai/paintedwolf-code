// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import {
  createRng,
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

describe("ScrollportMotion invariants for range leases and height transients", () => {
  for (const start of START_POSITIONS) {
    for (const reducedMotion of REDUCED_MOTION_MODES) {
      it(`holds range lease floors (I3) across generated sequences (start=${start}, reducedMotion=${reducedMotion})`, async () => {
        const i3Violations: string[] = [];
        let leaseObservations = 0;

        for (let i = 0; i < SEEDS_PER_CONFIGURATION; i += 1) {
          const seed = 0xc0b3 + START_POSITIONS.indexOf(start) * 1000 + (reducedMotion ? 500 : 0) + i;
          const result = await runScrollportSequence({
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
      it(`holds final-offset invariance across 1-3 frame height transients (I7) (start=${start}, reducedMotion=${reducedMotion})`, async () => {
        const i7Violations: string[] = [];

        for (let i = 0; i < SEEDS_PER_CONFIGURATION; i += 1) {
          const seed = 0xd0b3 + START_POSITIONS.indexOf(start) * 1000 + (reducedMotion ? 500 : 0) + i;
          const rng = createRng(seed ^ 0x71a5);
          const steps = 18;
          // Inject a random-size (25..140 px), 1..3 frame transient on a random row at a random frame.
          // For tail-pinned closes, both positive and negative transients on any row leave the final offset
          // identical; for unpinned mid-history/near-tail motions, perturb rows below the pressed header
          // with positive transients so the press anchor is not shifted before a click.
          const injectFrame = 2 + Math.floor(rng() * (steps - 5));
          const rowIndex = start === "tail" ? Math.floor(rng() * 12) : 11;
          const sign = start === "tail" ? (rng() < 0.5 ? -1 : 1) : 1;
          const delta = sign * (25 + Math.floor(rng() * 115));
          const durationFrames = 1 + Math.floor(rng() * 3);

          const allowedActions = start === "tail"
            ? (["close", "second-click"] as const)
            : (["open", "close", "reverse", "second-click"] as const);
          const baseline = await runScrollportSequence({
            seed,
            start,
            reducedMotion,
            steps,
            allowedActions,
          });
          const withTransient = await runScrollportSequence({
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
