import { describe, expect, it } from "vitest";
import {
  evidenceRecordCountLabel,
  evidenceRecordDetailLines,
  evidenceShapeLabel,
  renderEvidenceRecordSummary,
} from "./evidence-shape-model.ts";

describe("evidence-shape-model", () => {

  it("summarizes url shape", () => {
    expect(
      renderEvidenceRecordSummary({
        shape: "url",
        urls: ["https://example.com/doc"],
      }),
    ).toBe("https://example.com/doc");
  });

  it("summarizes a multi-result url record with a remainder count", () => {
    expect(
      renderEvidenceRecordSummary({
        shape: "url",
        urls: ["https://a.example/1", "https://b.example/2", "https://c.example/3"],
      }),
    ).toBe("https://a.example/1 +2 more");
  });

  it("lists every grounded url beyond the headline in detail lines", () => {
    expect(
      evidenceRecordDetailLines({
        shape: "url",
        tool: "web_search",
        urls: ["https://a.example/1", "https://b.example/2", "https://c.example/3"],
      }),
    ).toEqual(["Tool: web_search", "https://b.example/2", "https://c.example/3"]);
  });

  it("summarizes artifact shape with flagged path for scan evidence", () => {
    expect(
      renderEvidenceRecordSummary({
        shape: "artifact",
        kind: "scan",
        path: "internal/auth/handler.go",
        excerpt: "SQL injection via string concatenation",
        urls: [],
      }),
    ).toBe("internal/auth/handler.go");
  });

  it("summarizes unknown shape generically", () => {
    expect(
      renderEvidenceRecordSummary({
        shape: "future_shape",
        kind: "novel",
        excerpt: "body",
        urls: [],
      }),
    ).toContain("body");
    expect(evidenceShapeLabel("future_shape")).toBe("future shape");
  });

  it("formats the evidence record total when capped, complete, or absent", () => {
    expect(evidenceRecordCountLabel(24, 61)).toBe("Showing 24 of 61 evidence records");
    expect(evidenceRecordCountLabel(2, 2)).toBe("2 evidence records");
    expect(evidenceRecordCountLabel(1, 1)).toBe("1 evidence record");
    expect(evidenceRecordCountLabel(2, undefined)).toBeNull();
    expect(evidenceRecordCountLabel(0, 0)).toBeNull();
  });
});
