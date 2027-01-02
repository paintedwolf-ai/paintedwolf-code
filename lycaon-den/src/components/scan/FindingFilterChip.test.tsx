import { fireEvent, render, screen } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { describe, expect, it } from "vitest";
import type {
  FindingLedgerState,
  FindingLevel,
  SecurityScannerState,
} from "../../api/types.ts";
import type { FindingLedgerModel } from "./create-finding-ledger.ts";
import { FindingFilterChip } from "./FindingFilterChip.tsx";

const SCANNERS: SecurityScannerState[] = [
  {
    id: "opengrep",
    name: "OpenGrep",
    status: "ready",
    bundled: true,
    kinds: ["sast"],
  } as unknown as SecurityScannerState,
  {
    id: "trivy",
    name: "Trivy",
    status: "ready",
    bundled: true,
    kinds: ["sca"],
  } as unknown as SecurityScannerState,
];

function createStubLedger(): FindingLedgerModel {
  const [levels, setLevels] = createSignal<ReadonlySet<FindingLevel>>(new Set());
  const [states, setStates] = createSignal<ReadonlySet<FindingLedgerState>>(new Set());
  const [scannerIds, setScannerIds] = createSignal<ReadonlySet<string>>(new Set());

  const toggle = <T,>(
    get: () => ReadonlySet<T>,
    set: (next: ReadonlySet<T>) => void,
    value: T,
  ) => {
    const next = new Set(get());
    if (next.has(value)) next.delete(value);
    else next.add(value);
    set(next);
  };

  return {
    levels,
    states,
    scannerIds,
    byLevel: () => ({ high: 2 }),
    counts: () => ({ open: 2 }),
    filtersActive: () => levels().size > 0 || states().size > 0 || scannerIds().size > 0,
    toggleLevel: (level: FindingLevel) => toggle(levels, setLevels, level),
    toggleState: (state: FindingLedgerState) => toggle(states, setStates, state),
    toggleScanner: (id: string) => toggle(scannerIds, setScannerIds, id),
    clearFilters: () => {
      setLevels(new Set<FindingLevel>());
      setStates(new Set<FindingLedgerState>());
      setScannerIds(new Set<string>());
    },
  } as unknown as FindingLedgerModel;
}

describe("FindingFilterChip", () => {
  it("matches scanner checkbox state to the active scanner filter and treats none checked as all", () => {
    const ledger = createStubLedger();
    render(() => (
      <FindingFilterChip
        ledger={ledger}
        scanners={SCANNERS}
        states={["open"]}
      />
    ));

    fireEvent.click(screen.getByTestId("ledger-filter"));
    flush();

    const opengrep = screen.getByTestId("ledger-filter-scanner-opengrep") as HTMLInputElement;
    const trivy = screen.getByTestId("ledger-filter-scanner-trivy") as HTMLInputElement;

    // With no scanner filter active, none are checked (all scanners shown).
    expect(opengrep.checked).toBe(false);
    expect(trivy.checked).toBe(false);
    expect([...ledger.scannerIds()]).toEqual([]);

    // Checking a scanner filters the request to that scanner only.
    fireEvent.click(opengrep);
    flush();
    expect(opengrep.checked).toBe(true);
    expect(trivy.checked).toBe(false);
    expect([...ledger.scannerIds()]).toEqual(["opengrep"]);

    // Unchecking the only checked scanner returns to no scanner filter (all scanners).
    fireEvent.click(opengrep);
    flush();
    expect(opengrep.checked).toBe(false);
    expect(trivy.checked).toBe(false);
    expect([...ledger.scannerIds()]).toEqual([]);
  });
});
