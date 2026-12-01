import { render, screen } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { expect, it } from "vitest";
import type { SourceInspectionBasis } from "../../api/types.ts";
import { SourceInspectionSummary } from "./SourceInspectionSummary.tsx";

it("separates sources inspected this turn from earlier evidence and reports omitted locations", () => {
  const [basis, setBasis] = createSignal<SourceInspectionBasis>({});
  render(() => <SourceInspectionSummary basis={basis()} />);
  expect(screen.getByText("No new sources inspected")).toBeTruthy();

  const reused = [{ kind: "read", path: "plan.md", line: 7 }];
  flush(() => setBasis({ reused }));
  const summary = screen.getByText("Earlier sources reused");
  expect(summary.nextElementSibling?.textContent).toContain("plan.md:7 reused read");

  flush(() => setBasis({
    reused,
    inspected: [
      { kind: "read", path: "main.go", line: 4, line_end: 8 },
      { kind: "list", path: "docs" },
    ],
    omitted: 2,
  }));
  expect(screen.getByText("Sources inspected this turn")).toBe(summary);
  expect(summary.nextElementSibling?.textContent).toContain("main.go:4–8 read");
  expect(summary.nextElementSibling?.textContent).toContain("docs list");
  expect(summary.nextElementSibling?.textContent).toContain("plan.md:7 reused read");
  expect(screen.getByText("2 additional locations")).toBeTruthy();
});
