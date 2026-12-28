import { readFileSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";
import {
  MAX_SECRET_VARIABLE_LENGTH,
  previewDerivedSecretVariableName,
} from "./managed-secret-reference.ts";

interface SecretOccupiedRange {
  stem: string;
  from: number;
  to: number;
}

interface SecretVariableFixtureCase {
  name: string;
  label: string;
  occupied?: string[];
  occupied_ranges?: SecretOccupiedRange[];
  expected: string;
  suffixed: boolean;
}

interface SecretVariableFixture {
  cases: SecretVariableFixtureCase[];
}

const FIXTURE_PATH = join(
  import.meta.dirname,
  "../../../schemas/fixtures/secret-variable-names.json",
);

const fixture = JSON.parse(readFileSync(FIXTURE_PATH, "utf8")) as SecretVariableFixture;

function expandOccupied(tc: SecretVariableFixtureCase): Set<string> | undefined {
  const occupied = tc.occupied ?? [];
  const ranges = tc.occupied_ranges ?? [];
  if (occupied.length === 0 && ranges.length === 0) return undefined;
  const used = new Set<string>(occupied);
  for (const range of ranges) {
    for (let n = range.from; n <= range.to; n++) {
      const suffix = `_${n}`;
      const stemLen = Math.min(range.stem.length, MAX_SECRET_VARIABLE_LENGTH - suffix.length);
      used.add(range.stem.slice(0, stemLen) + suffix);
    }
  }
  return used;
}

describe("previewDerivedSecretVariableName", () => {
  it("loads non-empty shared parity fixture", () => {
    expect(fixture.cases.length).toBeGreaterThan(0);
  });

  it.each(fixture.cases)("matches backend parity case: $name", (tc) => {
    const existing = expandOccupied(tc);
    expect(previewDerivedSecretVariableName(tc.label, existing)).toBe(tc.expected);
  });
});
