import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import type { SearchFacet } from "../../api/types.ts";
import { SearchFilterMenu } from "./SearchFilterMenu.tsx";

function renderMenu(overrides?: {
  query?: string;
  include?: string;
  exclude?: string;
  facets?: SearchFacet[];
}) {
  const onQueryChange = vi.fn();
  const onIncludeChange = vi.fn();
  const onExcludeChange = vi.fn();
  render(() => (
    <SearchFilterMenu
      query={overrides?.query ?? "auth kind:code"}
      facets={
        overrides?.facets ?? [
          { key: "kind", values: [{ value: "code", count: 3 }] },
          {
            key: "verified",
            values: [
              { value: "false", count: 2 },
              { value: "true", count: 5 },
            ],
          },
          { key: "source", values: [{ value: "tool", count: 4 }] },
        ]
      }
      onQueryChange={onQueryChange}
      include={overrides?.include ?? ""}
      exclude={overrides?.exclude ?? ""}
      onIncludeChange={onIncludeChange}
      onExcludeChange={onExcludeChange}
    />
  ));
  return { onQueryChange, onIncludeChange, onExcludeChange };
}

describe("SearchFilterMenu", () => {
  it("keeps result types out of Filter and exposes other facets", () => {
    renderMenu();
    expect(screen.queryByTestId("search-facet-kind-code")).toBeNull();
    expect(screen.queryByTestId("search-facet-verified-true")).toBeNull();
    expect(screen.queryByTestId("search-facet-verified-false")).toBeNull();
    expect(screen.getByTestId("search-filter-verified-any")).toBeTruthy();
    expect(screen.getByTestId("search-filter-verified-true")).toBeTruthy();
    expect(screen.getByTestId("search-filter-verified-false")).toBeTruthy();
    expect(screen.getByTestId("search-facet-source-tool")).toBeTruthy();
    expect(screen.getAllByRole("checkbox")).toHaveLength(1);
    expect(screen.getByTestId("search-include-glob")).toBeTruthy();
    expect(screen.getByTestId("search-exclude-glob")).toBeTruthy();
  });

  it("sets verification as one explicit status choice", () => {
    const { onQueryChange } = renderMenu();
    fireEvent.click(screen.getByTestId("search-filter-verified-false"));
    expect(onQueryChange).toHaveBeenCalledWith("auth kind:code verified:false");
  });

  it("returns verification to any status without touching selected types", () => {
    const { onQueryChange } = renderMenu({
      query: "auth kind:evidence verified:false project:current",
    });
    fireEvent.click(screen.getByTestId("search-filter-verified-any"));
    expect(onQueryChange).toHaveBeenCalledWith(
      "auth kind:evidence project:current",
    );
  });

  it("rewrites the DSL when a dynamic facet is toggled", () => {
    const { onQueryChange } = renderMenu();
    fireEvent.click(screen.getByTestId("search-facet-source-tool"));
    expect(onQueryChange).toHaveBeenCalledWith("auth kind:code source:tool");
  });

  it("keeps selector patterns and clears advanced filters", () => {
    const { onQueryChange, onIncludeChange, onExcludeChange } = renderMenu({
      query: "kind:code verified:false source:tool project:current",
      include: "src/**",
      exclude: "vendor/**",
    });
    fireEvent.input(screen.getByTestId("search-include-glob"), {
      target: { value: "docs/**" },
    });
    expect(onIncludeChange).toHaveBeenCalledWith("docs/**");

    fireEvent.click(screen.getByTestId("search-filter-clear"));
    expect(onQueryChange).toHaveBeenCalledWith("kind:code project:current");
    expect(onIncludeChange).toHaveBeenCalledWith("");
    expect(onExcludeChange).toHaveBeenCalledWith("");
  });

  it("always exposes verification and file-pattern filters", () => {
    const { onQueryChange, onIncludeChange, onExcludeChange } = renderMenu({ facets: [] });
    expect(screen.getByTestId("search-filter-menu")).toBeTruthy();
    expect(screen.queryAllByRole("checkbox")).toHaveLength(0);

    fireEvent.click(screen.getByTestId("search-filter-verified-true"));
    expect(onQueryChange).toHaveBeenCalledWith("auth kind:code verified:true");

    fireEvent.input(screen.getByTestId("search-include-glob"), {
      target: { value: "src/**" },
    });
    expect(onIncludeChange).toHaveBeenCalledWith("src/**");

    fireEvent.input(screen.getByTestId("search-exclude-glob"), {
      target: { value: "dist/**" },
    });
    expect(onExcludeChange).toHaveBeenCalledWith("dist/**");
  });
});

it("offers explicit dependency discovery and clears the option with filters", () => {
  const change = vi.fn();
  render(() => (
    <SearchFilterMenu
      query="needle"
      facets={[]}
      onQueryChange={() => {}}
      include=""
      exclude=""
      onIncludeChange={() => {}}
      onExcludeChange={() => {}}
      includeDependencies={true}
      onIncludeDependenciesChange={change}
    />
  ));
  fireEvent.click(screen.getByTestId("search-include-dependencies"));
  expect(change).toHaveBeenNthCalledWith(1, false);
  fireEvent.click(screen.getByTestId("search-filter-clear"));
  expect(change).toHaveBeenCalledTimes(2);
  expect(change).toHaveBeenNthCalledWith(2, false);
});
