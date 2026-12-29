import { setupGlobalSearchViewTests, searchMock } from "./global-search-test-harness.ts";
import { applySourceIndexCoverageEvent } from "../../files/source/source-index-events.ts";
import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import type { SourceIndexCoverageEvent } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { GlobalSearchView } from "./GlobalSearchView.tsx";

const ROOT = "root-a";

/** Answers like a project whose source catalog is walking: every answer reports the refresh. */
function walkingCatalog() {
  const state = { walking: true, path: "module_D/file_F.py" };
  searchMock.mockImplementation(async () => ({
    hits: [{ hit_id: `file:${state.path}`, hit_kind: "file", source: "code", project_id: "proj-a",
      root_id: ROOT, path: state.path, title: state.path.split("/").pop() }],
    status: state.walking ? "partial" : "complete",
    exhaustive: !state.walking,
    total_hits: 1,
    count_relation: state.walking ? "lower_bound" : "exact",
    facets_exhaustive: true,
    facets: [],
    interpreted: { scope: "current", filters: [] },
    issues: state.walking ? [{ executor: "code", reason: "catalog_refreshing", count: 1 }] : [],
  }));
  return state;
}

function coverage(revision: number, refreshing: boolean): SourceIndexCoverageEvent {
  return { project_id: "proj-a", root_id: ROOT, state: "ready", discovery_complete: true, refreshing, revision };
}

/** The hosted driver selects all and pastes, which the field receives as one input. */
function paste(value: string) {
  fireEvent.input(screen.getByTestId("search-query-input"), { target: { value } });
}

function renderView(originProjectId: string | null) {
  render(() => <GlobalSearchView projects={[]} originProjectId={originProjectId}
    originName={originProjectId ? "Alpha" : null} appStore={createAppStore()} onNavigate={vi.fn()} />);
}

describe("GlobalSearchView requests", () => {
  setupGlobalSearchViewTests();

  for (const origin of ["proj-a", null]) {
    it(`sends one search per entered query while the catalog walks (${origin ? "project" : "global"} view)`, async () => {
      vi.useFakeTimers();
      walkingCatalog();
      renderView(origin);
      await vi.advanceTimersByTimeAsync(30_000);
      searchMock.mockClear();

      paste("kind:file module_D/file_F.py");
      await vi.advanceTimersByTimeAsync(30_000);
      expect(searchMock).toHaveBeenCalledTimes(1);
      expect(screen.getAllByTestId("search-result-row")).toHaveLength(1);

      paste("kind:file module_E/file_G.py");
      await vi.advanceTimersByTimeAsync(30_000);
      expect(searchMock).toHaveBeenCalledTimes(2);
      expect(searchMock.mock.calls.map(([query]) => query)).toEqual(
        ["kind:file module_D/file_F.py", "kind:file module_E/file_G.py"]
          .map((query) => origin ? `${query} project:current` : query),
      );
    });
  }

  it("refreshes once when the index publishes a new generation, not when a pass starts", async () => {
    vi.useFakeTimers();
    const catalog = walkingCatalog();
    applySourceIndexCoverageEvent(coverage(3, false));
    renderView("proj-a");
    paste("kind:file module_D/file_F.py");
    await vi.advanceTimersByTimeAsync(30_000);
    searchMock.mockClear();

    applySourceIndexCoverageEvent(coverage(3, true));
    await vi.advanceTimersByTimeAsync(30_000);
    expect(searchMock).toHaveBeenCalledTimes(0);

    catalog.walking = false;
    catalog.path = "module_D/file_F2.py";
    applySourceIndexCoverageEvent(coverage(4, false));
    await vi.advanceTimersByTimeAsync(30_000);
    expect(searchMock).toHaveBeenCalledTimes(1);
    expect(searchMock.mock.calls[0]?.[0]).toBe("kind:file module_D/file_F.py project:current");
    expect(screen.getByTestId("search-result-row").textContent).toContain("file_F2.py");
  });

  it("stops automatic symbol_pending retries after 20 attempts and lets Continue searching resume", async () => {
    vi.useFakeTimers();
    renderView("proj-a");
    await vi.advanceTimersByTimeAsync(30_000);
    searchMock.mockClear();

    let pending = true;
    searchMock.mockImplementation(async () => ({
      hits: [
        {
          hit_id: "sym:render",
          hit_kind: "symbol",
          source: "code",
          project_id: "proj-a",
          root_id: ROOT,
          path: "src/view.ts",
          title: "render",
        },
      ],
      status: pending ? "partial" : "complete",
      exhaustive: !pending,
      total_hits: 1,
      count_relation: pending ? "lower_bound" : "exact",
      facets_exhaustive: true,
      facets: [],
      interpreted: { scope: "current", filters: [] },
      issues: pending ? [{ executor: "code", reason: "symbol_pending", count: 1 }] : [],
    }));

    paste("kind:symbol render");
    await vi.advanceTimersByTimeAsync(120_000);

    // 1 foreground + 1 complete refinement + 20 automatic symbol_pending retries = 22 calls.
    expect(searchMock).toHaveBeenCalledTimes(22);
    const continueButton = screen.getByTestId("search-symbol-continue");
    expect(continueButton.textContent).toContain("Continue searching");

    // No further automatic retries fire once the cap is reached.
    await vi.advanceTimersByTimeAsync(60_000);
    expect(searchMock).toHaveBeenCalledTimes(22);

    // Clicking Continue searching dispatches a new request.
    pending = false;
    fireEvent.click(continueButton);
    await vi.advanceTimersByTimeAsync(100);
    expect(searchMock).toHaveBeenCalledTimes(23);
    expect(screen.queryByTestId("search-symbol-continue")).toBeNull();
  });
});
