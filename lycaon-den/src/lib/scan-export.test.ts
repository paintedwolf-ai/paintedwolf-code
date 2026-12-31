import { describe, expect, it } from "vitest";
import type { SecurityFinding } from "../api/types.ts";
import {
  buildFindingsExportBlob,
  findingsExportFilename,
  findingsToCsv,
  findingsToJsonl,
} from "./scan-export.ts";

const highFinding: SecurityFinding = {
  rule_id: "r-high",
  level: "high",
  message: "High issue",
  locations: [{ uri: "a.go", start_line: 1 }],
  fingerprints: { primary: "fp-h" },
  tool: { driver_id: "opengrep", name: "OpenGrep" },
  properties: { lycaon: { hint_code: "H1" } },
};

const findings: SecurityFinding[] = [
  highFinding,
  {
    rule_id: "r-low",
    level: "low",
    message: "Low issue",
    locations: [{ uri: "b.go", start_line: 2 }],
    fingerprints: { primary: "fp-l" },
    tool: { driver_id: "opengrep", name: "OpenGrep" },
  },
];

function parseCsvRow(line: string): string[] {
  const cells: string[] = [];
  let cur = "";
  let inQuotes = false;
  for (let i = 0; i < line.length; i += 1) {
    const ch = line[i]!;
    if (inQuotes) {
      if (ch === '"' && line[i + 1] === '"') {
        cur += '"';
        i += 1;
      } else if (ch === '"') {
        inQuotes = false;
      } else {
        cur += ch;
      }
    } else if (ch === '"') {
      inQuotes = true;
    } else if (ch === ",") {
      cells.push(cur);
      cur = "";
    } else {
      cur += ch;
    }
  }
  cells.push(cur);
  return cells;
}

describe("scan-export", () => {
  it("retains complete evidence in JSONL and CSV", () => {
    const finding: SecurityFinding = {
      ...highFinding,
      message: 'Line 1, "quoted"\nLine 2',
      dataflow: {
        source: { location: { uri: "app.py", start_line: 7 }, callee: { location: { uri: "app.py", start_line: 2 } } },
        intermediates: [{ uri: "app.py", start_line: 8 }],
        sink: { location: { uri: "app.py", start_line: 9 } },
      },
    };
    expect(JSON.parse(findingsToJsonl([finding])).dataflow).toEqual(finding.dataflow);
    const csv = findingsToCsv([finding]);
    const headerEnd = csv.indexOf("\n");
    const headers = parseCsvRow(csv.slice(0, headerEnd));
    const values = parseCsvRow(csv.slice(headerEnd + 1));
    const dataflowIdx = headers.indexOf("dataflow");
    expect(dataflowIdx).toBeGreaterThanOrEqual(0);
    const decoded = JSON.parse(values[dataflowIdx]!);
    expect(decoded.source).toEqual(finding.dataflow!.source);
    expect(decoded.intermediates).toEqual(finding.dataflow!.intermediates);
    expect(decoded.sink).toEqual(finding.dataflow!.sink);
  });
  it("builds jsonl and csv blobs", () => {
    const jsonl = findingsToJsonl(findings);
    expect(jsonl).toContain('"level":"high"');
    expect(jsonl.trim().split("\n")).toHaveLength(2);

    const csv = findingsToCsv(findings);
    expect(csv.split("\n")[0]).toContain("level,rule_id");
    expect(csv).toContain("High issue");

    const blob = buildFindingsExportBlob(findings, "csv");
    expect(blob.type).toContain("text/csv");
    expect(blob.size).toBeGreaterThan(10);
  });

  it("names export files by scope", () => {
    expect(findingsExportFilename("abc", "jsonl", "run")).toBe(
      "scan-abc-run.jsonl",
    );
    expect(findingsExportFilename("abc", "csv", "visible")).toBe(
      "scan-abc-visible.csv",
    );
  });
});
