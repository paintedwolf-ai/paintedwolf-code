import { afterEach, describe, expect, it, vi } from "vitest";
import {
  listRecentActionIds,
  listRecentQueries,
  recordRecentAction,
  recordRecentQuery,
} from "./search-history.ts";

const STORAGE_KEY = "den.search.history";

afterEach(() => {
  vi.restoreAllMocks();
  localStorage.removeItem(STORAGE_KEY);
});

describe("search history storage resilience", () => {
  it("does not throw when localStorage is full on write", () => {
    const setItem = vi.spyOn(localStorage, "setItem").mockImplementation(() => {
      throw new DOMException("QuotaExceededError", "QuotaExceededError");
    });

    expect(() => recordRecentQuery("kind:code alpha", "proj-1")).not.toThrow();
    expect(() => recordRecentAction("search.open")).not.toThrow();
    expect(setItem).toHaveBeenCalledTimes(2);
    expect(listRecentQueries()).toEqual([]);
    expect(listRecentActionIds()).toEqual([]);
  });

  it("drops invalid recent entries when reading from storage", () => {
    localStorage.setItem(
      STORAGE_KEY,
      JSON.stringify({
        recent: [
          null,
          42,
          { query: "", originProjectId: null, ranAt: "2026-01-01T00:00:00.000Z" },
          { query: "   ", originProjectId: "p1", ranAt: "2026-01-01T00:00:00.000Z" },
          { query: "missing-ranAt", originProjectId: null },
          { query: "bad-origin", originProjectId: 123, ranAt: "2026-01-01T00:00:00.000Z" },
          { query: "valid query", originProjectId: "proj-1", ranAt: "2026-01-01T00:00:00.000Z" },
          { query: "valid global", originProjectId: null, ranAt: "2026-01-02T00:00:00.000Z" },
        ],
        recentActions: ["cmd.valid", 99, null, ""],
      }),
    );

    expect(listRecentQueries()).toEqual([
      { query: "valid query", originProjectId: "proj-1", ranAt: "2026-01-01T00:00:00.000Z" },
      { query: "valid global", originProjectId: null, ranAt: "2026-01-02T00:00:00.000Z" },
    ]);
    expect(listRecentActionIds()).toEqual(["cmd.valid"]);
  });
});
