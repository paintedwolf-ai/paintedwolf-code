// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import {
  createRng,
  findI1Violations,
  findI2ViolationsForCloses,
  findI2ViolationsForDisclosures,
  findI4ViolationsForCloses,
  runScrollportSequence,
  summarizeCloseCoverage,
  type InvariantRunResult,
  type StartPosition,
} from "./test/scrollport-invariants-harness.ts";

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
        const skippedTransients: string[] = [];
        let checkedPairs = 0;
        let checkedPositive = 0;
        let checkedNegative = 0;

        // Remaining exclusions (recorded by the harness from real run state, never by row/sign bans):
        // - press_during_transient_above: a click landed while a transient was live above the pressed
        //   header, shifting the press anchor's reference top relative to the baseline click.
        // - press_ended_before_transient: a press anchor carried the transient's onset on a row above
        //   it and ended before the transient recovered.
        // - unpinned_negative_clamp: an unpinned viewport with no lease was natively clamped by a
        //   negative transient; an unpinned viewport does not scroll down when content grows back.
        // - wheel_clamped_during_transient: a wheel event hit the transient-perturbed scroll max.
        for (let i = 0; i < 30; i += 1) {
          const seed = 0xd0b3 + START_POSITIONS.indexOf(start) * 1000 + (reducedMotion ? 500 : 0) + i;
          const rng = createRng(seed ^ 0x71a5);
          const steps = 18;
          const injectFrame = 2 + Math.floor(rng() * (steps - 5));
          const rowIndex = Math.floor(rng() * 12);
          const sign = rng() < 0.5 ? -1 : 1;
          const delta = sign * (25 + Math.floor(rng() * 115));
          const durationFrames = 1 + Math.floor(rng() * 3);

          const allowedActions = start === "tail"
            ? (["open", "close", "second-click", "wheel"] as const)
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

          if (!withTransient.injectedTransientApplied) {
            skippedTransients.push(
              `seed=${seed} start=${start} reduced=${reducedMotion} transient(f=${injectFrame},row=${rowIndex},delta=${delta},dur=${durationFrames}) was never applied`,
            );
            continue;
          }
          if (withTransient.i7Exclusions.size > 0) continue;
          checkedPairs += 1;
          if (delta > 0) checkedPositive += 1;
          else checkedNegative += 1;

          if (Math.abs(withTransient.finalOffset - baseline.finalOffset) > 1) {
            i7Violations.push(
              `seed=${seed} start=${start} reduced=${reducedMotion} ` +
                `transient(f=${injectFrame},row=${rowIndex},delta=${delta},dur=${durationFrames}): ` +
                `finalOffset=${withTransient.finalOffset} !== baseline=${baseline.finalOffset}`,
            );
          }
        }

        expect(skippedTransients).toEqual([]);
        expect(checkedPairs).toBeGreaterThanOrEqual(10);
        expect(checkedPositive).toBeGreaterThanOrEqual(4);
        expect(checkedNegative).toBeGreaterThanOrEqual(4);
        expect(i7Violations).toEqual([]);
      });
    }
  }

  it("reports whether a planned height transient was actually applied", async () => {
    const applied = await runScrollportSequence({
      seed: 0xd0b3,
      start: "tail",
      reducedMotion: false,
      steps: 18,
      allowedActions: ["open", "close", "second-click", "wheel"],
      injectedTransient: { frame: 3, rowIndex: 2, delta: 60, durationFrames: 2 },
    });
    expect(applied.injectedTransientApplied).toBe(true);

    const skipped = await runScrollportSequence({
      seed: 0xd0b3,
      start: "tail",
      reducedMotion: false,
      steps: 6,
      allowedActions: ["open", "close"],
      injectedTransient: { frame: 10000, rowIndex: 2, delta: 60, durationFrames: 2 },
    });
    expect(skipped.injectedTransientApplied).toBe(false);
  });
});

describe("ScrollportMotion single layout correction per frame (I1 single write, I2 no disclosure reversal, I6 clamp-independent correction)", () => {
  for (const start of START_POSITIONS) {
    for (const reducedMotion of REDUCED_MOTION_MODES) {
      it(`holds I1 (at most one application write per frame), I2 (no reversal during one disclosure motion), and I6 (no layout correction from a same-frame clamp) (start=${start}, reducedMotion=${reducedMotion})`, async () => {
        const i1Violations: string[] = [];
        const i2Violations: string[] = [];
        const i6Violations: string[] = [];
        let checkedDisclosures = 0;
        let clampObservations = 0;

        for (let i = 0; i < SEEDS_PER_CONFIGURATION; i += 1) {
          const seed = 0xc0b4 + START_POSITIONS.indexOf(start) * 1000 + (reducedMotion ? 500 : 0) + i;
          const result = await runScrollportSequence({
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
