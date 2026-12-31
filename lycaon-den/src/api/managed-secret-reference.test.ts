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

  it("retains the last inclusive suffix in each fallback phase before advancing", () => {
    const addRange = (target: Set<string>, stem: string, from: number, to: number) => {
      for (let n = from; n <= to; n++) {
        const suffix = `_${n}`;
        const stemLen = Math.min(stem.length, MAX_SECRET_VARIABLE_LENGTH - suffix.length);
        target.add(stem.slice(0, stemLen) + suffix);
      }
    };

    // Primary phase (2..1024): 1024 is still eligible before SECRET_<base>.
    const occupied = new Set<string>(["API_KEY"]);
    addRange(occupied, "API_KEY", 2, 1023);
    expect(previewDerivedSecretVariableName("api key", occupied)).toBe("API_KEY_1024");
    occupied.add("API_KEY_1024");
    expect(previewDerivedSecretVariableName("api key", occupied)).toBe("SECRET_API_KEY");

    // Prefixed phase (SECRET_<base> 2..1024): 1024 is still eligible before SECRET_2.
    occupied.add("SECRET_API_KEY");
    addRange(occupied, "SECRET_API_KEY", 2, 1023);
    expect(previewDerivedSecretVariableName("api key", occupied)).toBe("SECRET_API_KEY_1024");
    occupied.add("SECRET_API_KEY_1024");
    expect(previewDerivedSecretVariableName("api key", occupied)).toBe("SECRET_2");

    // Global phase (SECRET 2..100000): 100000 is still eligible before bare SECRET.
    addRange(occupied, "SECRET", 2, 99999);
    expect(previewDerivedSecretVariableName("api key", occupied)).toBe("SECRET_100000");
    occupied.add("SECRET_100000");
    expect(previewDerivedSecretVariableName("api key", occupied)).toBe("SECRET");

    // Max-length stem trims to keep the _1024 suffix within MAX_SECRET_VARIABLE_LENGTH.
    const longStem = "A".repeat(MAX_SECRET_VARIABLE_LENGTH);
    const longOccupied = new Set<string>([longStem]);
    addRange(longOccupied, longStem, 2, 1023);
    const lastLong = previewDerivedSecretVariableName(longStem, longOccupied);
    expect(lastLong).toBe(`${"A".repeat(MAX_SECRET_VARIABLE_LENGTH - "_1024".length)}_1024`);
    expect(lastLong.length).toBe(MAX_SECRET_VARIABLE_LENGTH);
  });

  it("handles both array and Set iterables for occupied names", () => {
    expect(previewDerivedSecretVariableName("api key", ["API_KEY"])).toBe("API_KEY_2");
    expect(previewDerivedSecretVariableName("api key", new Set(["API_KEY"]))).toBe("API_KEY_2");
  });
});
