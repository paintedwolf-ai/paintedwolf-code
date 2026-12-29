import { describe, expect, it } from "vitest";
import type { ScannerCatalogEntry, ScannerSummary } from "../../api/types.ts";
import {
  scannerJobLabel,
  scannerJobPhrase,
  slotCandidates,
} from "./scanners-catalog-model.ts";

describe("scanner job names", () => {
  it("names a slot scanner by its job, not its engine", () => {
    expect(scannerJobLabel({ id: "gitleaks", label: "Gitleaks", categories: ["security", "secret"] })).toBe(
      "Secret scanner",
    );
  });

  it("keeps the catalog label for a scanner outside the three jobs", () => {
    const custom = { id: "license-check", label: "License check", categories: ["license"] };
    expect(scannerJobLabel(custom)).toBe("License check");
    expect(scannerJobPhrase(custom)).toBe("License check");
    expect(scannerJobLabel({ id: "bare" })).toBe("bare");
  });
});

describe("slotCandidates", () => {
  const scanner = (over: Partial<ScannerSummary>): ScannerSummary => ({
    id: "s1",
    label: "Scanner",
    driver: "external",
    categories: ["sast"],
    enabled: false,
    catalog_source: "user",
    ...over,
  } as ScannerSummary);

  const known = (over: Partial<ScannerCatalogEntry>): ScannerCatalogEntry => ({
    id: "k1",
    label: "Known",
    hint: "Known hint",
    categories: ["sast"],
    binary_found: true,
    ...over,
  } as ScannerCatalogEntry);

  it("distinguishes built-in, configured, and known-only installed vs missing entries", () => {
    const scanners: ScannerSummary[] = [
      scanner({ id: "builtin-sast", label: "Built-in", driver: "bundled", enabled: true, catalog_source: "host" }),
      scanner({ id: "ext-missing", label: "Missing Ext", driver: "external", enabled: false, issues: ["binary_missing"] }),
    ];
    const catalog: ScannerCatalogEntry[] = [
      known({ id: "known-ready", label: "Known Ready", binary_found: true }),
      known({ id: "known-missing", label: "Known Missing", binary_found: false }),
    ];

    const candidates = slotCandidates("sast", scanners, catalog);
    expect(
      candidates.map((c) => ({
        id: c.id,
        builtIn: c.builtIn,
        current: c.current,
        installed: c.installed,
        hasScanner: Boolean(c.scanner),
      })),
    ).toEqual([
      { id: "builtin-sast", builtIn: true, current: true, installed: true, hasScanner: true },
      { id: "ext-missing", builtIn: false, current: false, installed: false, hasScanner: true },
      { id: "known-ready", builtIn: false, current: false, installed: true, hasScanner: false },
      { id: "known-missing", builtIn: false, current: false, installed: false, hasScanner: false },
    ]);
  });

  it("does not offer duplicate creation or borrow metadata when a custom scanner reuses a known id in another category", () => {
    const scanners: ScannerSummary[] = [
      scanner({
        id: "trivy",
        label: "Custom Trivy SAST",
        description: "Custom SAST wrapper",
        categories: ["sast"],
        enabled: true,
      }),
    ];
    const catalog: ScannerCatalogEntry[] = [
      known({
        id: "trivy",
        label: "Trivy SCA",
        hint: "Dependency vulnerability scanner",
        categories: ["sca"],
        binary_found: true,
      }),
      known({
        id: "grype",
        label: "Grype",
        hint: "Alternate SCA scanner",
        categories: ["sca"],
        binary_found: true,
      }),
    ];

    const sast = slotCandidates("sast", scanners, catalog);
    expect(sast).toHaveLength(1);
    expect(sast[0]).toMatchObject({
      id: "trivy",
      label: "Custom Trivy SAST",
      description: "Custom SAST wrapper",
      known: undefined,
    });

    const sca = slotCandidates("sca", scanners, catalog);
    expect(sca.map((c) => c.id)).toEqual(["grype"]);
  });
});
