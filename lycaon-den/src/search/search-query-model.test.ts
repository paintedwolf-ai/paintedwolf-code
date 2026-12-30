import { describe, expect, it } from "vitest";
import {
  appendPivotFilter,
  applyFieldSuggestion,
  filterToken,
  formatLintMessage,
  lintFromApiError,
  removeFilterToken,
  setQueryFilter,
  applyValueSuggestion,
  composeQueryWithProjectScope,
  DSL_FIELD_ALLOWLIST,
  exploreCitationRowQuery,
  exploreDslField,
  queryFilterActive,
  fieldSuggestionsAtCursor,
  groupHitsByProject,
  insertTextAtFilterBoundary,
  isFilterBoundaryAtCursor,
  lintSearchQuery,
  projectScopeIsCurrent,
  projectScopedCodeQuery,
  quoteFilterValue,
  rewriteProjectScope,
  searchQueryFreeText,
  segmentSearchQuery,
  stripProjectScopeToken,
  toggleQueryFilter,
  toggleResultType,
  phraseHintFor,
  resultTypeActive,
  valueSuggestionsAtCursor,
} from "./search-query-model.ts";
import { SEARCH_PARSE_ERROR_KIND } from "../api/vocab.generated.ts";
import { SEARCH_RESULT_TYPE_BY_ID, SEARCH_RESULT_TYPES } from "./search-result-types.ts";

describe("search-query-model", () => {
  it("treats non-allowlisted field-like tokens as prose (no lint)", () => {
    expect(lintSearchQuery("foo:bar")).toBeNull();
    expect(lintSearchQuery("Error: failed")).toBeNull();
    expect(lintSearchQuery("don't break")).toBeNull();
    expect(DSL_FIELD_ALLOWLIST).not.toContain("type");
  });

  it("segments only allowlisted filters outside quoted prose", () => {
    expect(segmentSearchQuery("Error: failed kind:web")).toEqual([
      { type: "text", text: "Error: failed ", start: 0 },
      { type: "filter", field: "kind", value: "web", raw: "kind:web", start: 14 },
    ]);
    expect(searchQueryFreeText("Error: failed kind:web")).toBe("Error: failed");
    expect(segmentSearchQuery('"kind:web behavior"')).toEqual([
      { type: "text", text: '"kind:web behavior"', start: 0 },
    ]);
    expect(searchQueryFreeText('"kind:web behavior"')).toBe("kind:web behavior");
  });

  it("ignores grouping punctuation inside quoted prose", () => {
    expect(lintSearchQuery('"literal ( text"')).toBeNull();
    expect(projectScopeIsCurrent('"project:current"')).toBe(false);
    expect(stripProjectScopeToken('"project:current"')).toBe('"project:current"');
  });

  it("never lints free text, however it is punctuated", () => {
    expect(lintSearchQuery("plus one orient call — named wording/settings")).toBeNull();
    expect(lintSearchQuery("deliverables are not nameable")).toBeNull();
    expect(lintSearchQuery('Nomos "unclosed')).toBeNull();
    expect(lintSearchQuery("foo) bar (baz")).toBeNull();
    expect(lintSearchQuery("foo AND")).toBeNull();
  });

  it("hints at quoting for a sentence of bare words, not for a phrase", () => {
    expect(phraseHintFor("auth token")).toBeNull();
    expect(phraseHintFor("deliverables are not nameable")).toContain("quote");
    expect(phraseHintFor('"deliverables are not nameable"')).toBeNull();
    expect(phraseHintFor("kind:code auth token refresh")).toContain("quote");
  });

  it("lints empty value on allowlisted fields", () => {
    expect(lintSearchQuery("kind:")?.kind).toBe("empty_value");
  });

  it("lints empty query", () => {
    const lint = lintSearchQuery("   ");
    expect(lint?.kind).toBe("empty_query");
    expect(lint && formatLintMessage(lint)).not.toBe(lint?.message);
  });

  it("rewrites project scope", () => {
    expect(rewriteProjectScope("auth bug", "current")).toBe(
      "auth bug kind:code project:current",
    );
    expect(projectScopeIsCurrent("auth bug kind:code project:current")).toBe(true);
    expect(rewriteProjectScope("auth project:current", "everything")).toBe("auth");
  });

  it("selects kind:code when switching to project scope unless a kind is set", () => {
    expect(projectScopedCodeQuery("toolbar")).toBe(
      "toolbar kind:code project:current",
    );
    expect(projectScopedCodeQuery("")).toBe("kind:code project:current");
    expect(projectScopedCodeQuery("toolbar kind:code project:current")).toBe(
      "toolbar kind:code project:current",
    );
    expect(projectScopedCodeQuery("type:message")).toBe(
      "type:message kind:code project:current",
    );
    expect(rewriteProjectScope("kind:message auth", "current")).toBe(
      "kind:message auth project:current",
    );
    expect(rewriteProjectScope("kind:code auth", "current")).toBe(
      "kind:code auth project:current",
    );
  });

  it("strips and composes managed project scope", () => {
    expect(stripProjectScopeToken("auth project:current")).toBe("auth");
    expect(composeQueryWithProjectScope("auth", true)).toBe("auth project:current");
    expect(composeQueryWithProjectScope("", true)).toBe("project:current");
    expect(composeQueryWithProjectScope("auth", false)).toBe("auth");
    expect(composeQueryWithProjectScope("project:demo NOT project:other auth", true)).toBe(
      "NOT project:other auth project:current",
    );
    expect(rewriteProjectScope("project:demo NOT project:other auth", "current")).toBe(
      "NOT project:other auth kind:code project:current",
    );
  });

  it("starts typed text after a completed filter chip", () => {
    expect(insertTextAtFilterBoundary("kind:code", 9, 9, "a")).toEqual({
      query: "kind:code a",
      cursor: 11,
    });
    expect(
      insertTextAtFilterBoundary("auth kind:code", 14, 14, "needle"),
    ).toEqual({ query: "auth kind:code needle", cursor: 21 });
    expect(insertTextAtFilterBoundary("kind:code auth", 9, 9, "x")).toEqual({
      query: "kind:code x auth",
      cursor: 11,
    });
  });

  it("continues a filter value that typing can still complete", () => {
    expect(insertTextAtFilterBoundary("kind:f", 6, 6, "i")).toBeNull();
    expect(insertTextAtFilterBoundary("kind:fil", 8, 8, "e")).toBeNull();
    expect(insertTextAtFilterBoundary("kind:Fi", 7, 7, "L")).toBeNull();
    expect(insertTextAtFilterBoundary("path:src", 8, 8, "/")).toBeNull();
    expect(insertTextAtFilterBoundary("kind:file", 9, 9, "x")).toEqual({
      query: "kind:file x",
      cursor: 11,
    });
    expect(isFilterBoundaryAtCursor("kind:code", 9, 9)).toBe(true);
    expect(isFilterBoundaryAtCursor("kind:co", 7, 7)).toBe(false);
    expect(isFilterBoundaryAtCursor("path:src", 8, 8)).toBe(false);
  });

  it("leaves ordinary query edits alone", () => {
    expect(insertTextAtFilterBoundary("kind:code", 5, 5, "x")).toBeNull();
    expect(insertTextAtFilterBoundary("kind:code", 0, 4, "x")).toBeNull();
    expect(insertTextAtFilterBoundary("plain text", 10, 10, "x")).toBeNull();
    expect(insertTextAtFilterBoundary("kind:code", 9, 9, " ")).toBeNull();
  });

  it("suggests DSL fields at the cursor", () => {
    const ctx = fieldSuggestionsAtCursor("kind:code ver", 13);
    expect(ctx?.partial).toBe("ver");
    expect(ctx?.suggestions).toContain("verified");
  });

  it("applies a field suggestion with a trailing colon", () => {
    const ctx = fieldSuggestionsAtCursor("ki", 2)!;
    const applied = applyFieldSuggestion("ki", ctx, "kind", 2);
    expect(applied.query).toBe("kind:");
    expect(applied.cursor).toBe(5);
  });

  it("suggests facet values after field colon", () => {
    const ctx = valueSuggestionsAtCursor("kind:", 5, [
      {
        key: "kind",
        values: [
          { value: "code", count: 12 },
          { value: "finding", count: 3 },
        ],
      },
    ]);
    expect(ctx?.suggestions.map((v) => v.value)).toEqual(["code", "finding"]);
  });

  it("separates a completed value suggestion from following text", () => {
    expect(applyValueSuggestion("kind:coauth", "code", 7)).toEqual({
      query: "kind:code auth",
      cursor: 10,
    });
  });

  it("toggles query filters in the DSL string", () => {
    const withKind = toggleQueryFilter("auth", "kind", "code");
    expect(queryFilterActive(withKind, "kind", "code")).toBe(true);
    const without = toggleQueryFilter(withKind, "kind", "code");
    expect(without).toBe("auth");
  });

  it("removes filters by simplifying the Boolean expression", () => {
    expect(
      toggleQueryFilter("(kind:code OR kind:message) auth", "kind", "code"),
    ).toBe("kind:message auth");
    expect(
      stripProjectScopeToken("(project:current AND kind:code) OR kind:message"),
    ).toBe("kind:code OR kind:message");
    expect(stripProjectScopeToken("project:demo auth")).toBe("project:demo auth");
    expect(stripProjectScopeToken("project:demo auth project:current")).toBe(
      "project:demo auth",
    );
    expect(stripProjectScopeToken("NOT project:current auth")).toBe(
      "NOT project:current auth",
    );
  });

  it("quotes filter values containing parentheses and preserves quoted double spaces", () => {
    expect(quoteFilterValue("src/routes/(auth)/login.ts")).toBe(
      '"src/routes/(auth)/login.ts"',
    );
    const token = filterToken("path", "src/routes/(auth)/login.ts");
    expect(token).toBe('path:"src/routes/(auth)/login.ts"');
    expect(queryFilterActive(token, "path", "src/routes/(auth)/login.ts")).toBe(
      true,
    );
    expect(
      composeQueryWithProjectScope('"foo  bar"   baz', true),
    ).toBe('"foo  bar" baz project:current');
    expect(
      composeQueryWithProjectScope("'alpha  beta'   gamma", false),
    ).toBe("'alpha  beta' gamma");
  });

  it("appends pivot filters without duplicates", () => {
    const q = appendPivotFilter("auth", "session", "abc");
    expect(q).toContain("session:abc");
    expect(appendPivotFilter(q, "session", "abc")).toBe(q);
  });

  it("round-trips appended pivot filters with spaces, quotes, parens, and operators through scanSearchQuery", async () => {
    const { scanSearchQuery } = await import("./search-query-syntax.ts");
    const allowed = new Set(DSL_FIELD_ALLOWLIST);
    const values = [
      "src/my dir/file.ts",
      'say "hi" \\ bye',
      "don't/stop.ts",
      "src/routes/(auth)/login.ts",
      "AND",
      "OR",
      "NOT",
      "a:b",
      "-flag",
    ];
    for (const value of values) {
      const q = appendPivotFilter("auth", "path", value);
      const filters = scanSearchQuery(q, allowed).filter((t) => t.kind === "filter");
      expect(filters, `value=${JSON.stringify(value)} query=${JSON.stringify(q)}`).toHaveLength(1);
      expect(filters[0]?.field).toBe("path");
      expect(filters[0]?.value).toBe(value);
      expect(appendPivotFilter(q, "path", value)).toBe(q);
    }
  });

  it("groups hits with origin project first", () => {
    const groups = groupHitsByProject(
      [
        {
          hit_id: "web-b",
          hit_kind: "web",
          source: "tool",
          project_id: "b",
          project_name: "Beta",
          title: "Beta result",
        },
        {
          hit_id: "web-a",
          hit_kind: "web",
          source: "tool",
          project_id: "a",
          project_name: "Alpha",
          title: "Alpha result",
        },
      ],
      "a",
    );
    expect(groups[0]?.projectId).toBe("a");
    expect(groups[0]?.isOrigin).toBe(true);
  });

  it("loads the shared grammar catalog", () => {
    expect(DSL_FIELD_ALLOWLIST).toContain("project");
    expect(new Set(DSL_FIELD_ALLOWLIST).size).toBe(DSL_FIELD_ALLOWLIST.length);
  });

  it("builds explore DSL for citation pivots", () => {
    expect(exploreDslField("session", "sess-1")).toBe("session:sess-1");
    expect(exploreDslField("leg", "leg-1")).toBe("leg:leg-1");
    expect(exploreCitationRowQuery({ handle: "read#1", path: "src/a.go" })).toBe(
      "handle:read#1",
    );
    expect(exploreCitationRowQuery({ path: "src/a.go" })).toBe("path:src/a.go");
  });
});

describe("filter polarity", () => {
  it("does not light a chip for a negated filter", () => {
    const query = "NOT kind:message auth";
    expect(queryFilterActive(query, "kind", "message")).toBe(false);
  });

  it("removes a negated filter without touching the positive twin", () => {
    const query = "kind:code auth NOT kind:message";
    const next = removeFilterToken(query, "kind", "message", true);
    expect(next).toContain("kind:code");
    expect(next).not.toContain("kind:message");
  });
});

describe("same-field multi-select", () => {
  it("composes an OR group instead of an impossible AND", () => {
    const one = toggleQueryFilter("auth", "kind", "code");
    const two = toggleQueryFilter(one, "kind", "message");
    expect(two).toContain("(kind:code OR kind:message)");
    const three = toggleQueryFilter(two, "kind", "web");
    expect(three).toContain("(kind:code OR kind:message OR kind:web)");
  });

  it("collapses back to a bare filter when one value remains", () => {
    const two = toggleQueryFilter(
      toggleQueryFilter("auth", "kind", "code"),
      "kind",
      "message",
    );
    const one = toggleQueryFilter(two, "kind", "code");
    expect(one).toContain("kind:message");
    expect(one).not.toContain("OR");
  });

  it("adding a value lifts its own negation", () => {
    const next = toggleQueryFilter("NOT kind:code auth", "kind", "code");
    expect(next).not.toContain("NOT");
    expect(queryFilterActive(next, "kind", "code")).toBe(true);
  });

  it("keeps AND semantics for non-equality fields", () => {
    const next = toggleQueryFilter("auth path:src/*", "path", "docs/*");
    expect(next).not.toContain("OR");
    expect(next).toContain("path:src/*");
    expect(next).toContain("path:docs/*");
  });
});

describe("search result types", () => {
  const evidence = SEARCH_RESULT_TYPE_BY_ID.evidence;
  const code = SEARCH_RESULT_TYPE_BY_ID.code;
  const symbols = SEARCH_RESULT_TYPE_BY_ID.symbols;

  it("lists one family per selector in tab order", () => {
    expect(SEARCH_RESULT_TYPES.map((type) => type.id)).toEqual([
      "messages",
      "files",
      "symbols",
      "code",
      "evidence",
    ]);
    expect(symbols.kinds).toEqual(["symbol"]);
    expect(evidence.kinds).toContain("web");
  });

  it("selects and clears the Symbols family", () => {
    const next = toggleResultType("ParseConfig", symbols);
    expect(next).toContain("kind:symbol");
    expect(resultTypeActive(next, symbols)).toBe(true);
    expect(toggleResultType(next, symbols)).toBe("ParseConfig");
  });

  it("adds Evidence to Code as one OR selection of every evidence kind", () => {
    const next = toggleResultType("auth kind:code", evidence);
    for (const kind of ["code", ...evidence.kinds]) expect(next).toContain(`kind:${kind}`);
    expect(next).not.toContain("NOT kind:");
    expect(resultTypeActive(next, code)).toBe(true);
    expect(resultTypeActive(next, evidence)).toBe(true);
    expect(toggleResultType(next, evidence)).toBe("auth kind:code");
  });

  it("completes a partly selected family instead of clearing it", () => {
    const partial = "auth kind:web";
    expect(resultTypeActive(partial, evidence)).toBe(false);
    expect(resultTypeActive(toggleResultType(partial, evidence), evidence)).toBe(true);
  });

  it("does not light a type selector for a negated kind", () => {
    expect(resultTypeActive("NOT kind:evidence auth", evidence)).toBe(false);
  });
});

describe("single-value filter replacement", () => {
  it("sets and clears verification without touching type or scope", () => {
    const verified = setQueryFilter(
      "kind:evidence project:current",
      "verified",
      "false",
    );
    expect(verified).toContain("verified:false");
    expect(setQueryFilter(verified, "verified")).toBe(
      "kind:evidence project:current",
    );
  });

  it("replaces an existing verification choice", () => {
    expect(setQueryFilter("verified:true auth", "verified", "false")).toBe(
      "auth verified:false",
    );
  });
});

describe("filter token quoting", () => {
  it("escapes quotes so the token survives a re-parse", () => {
    expect(filterToken("path", 'a "b" c')).toBe(String.raw`path:"a \"b\" c"`);
    expect(filterToken("kind", "code")).toBe("kind:code");
  });
});

describe("lintFromApiError", () => {
  it("maps host details onto the lint shape", () => {
    expect(
      lintFromApiError({
        message: "unknown kind value",
        details: { offset: 5, field: "kind", kind: "invalid_value" },
      }),
    ).toEqual({
      offset: 5,
      field: "kind",
      kind: "invalid_value",
      message: "unknown kind value",
    });
  });

  it("recognizes every declared wire SearchParseErrorKind without falling back to unknown", () => {
    const declared = Object.values(SEARCH_PARSE_ERROR_KIND);
    expect(declared.length).toBeGreaterThan(0);
    for (const kind of declared) {
      const lint = lintFromApiError({
        message: `problem (${kind})`,
        details: { offset: 3, field: "kind", kind },
      });
      expect(lint.kind).toBe(kind);
      expect(formatLintMessage(lint).length).toBeGreaterThan(0);
    }
  });

  it("keeps an undeclared or unrecognized kind unknown and shows the host's message", () => {
    for (const details of [undefined, { kind: "future_kind" }]) {
      const lint = lintFromApiError({ message: "boom", details });
      expect(lint).toEqual({ offset: 0, kind: "unknown", message: "boom" });
      expect(formatLintMessage(lint)).toBe("boom");
    }
  });

  it("groups top-level OR before appending kind and project scope, leaving quoted OR untouched", () => {
    expect(composeQueryWithProjectScope("alpha OR beta", true)).toBe(
      "(alpha OR beta) project:current",
    );
    expect(composeQueryWithProjectScope("(alpha OR beta)", true)).toBe(
      "(alpha OR beta) project:current",
    );
    expect(composeQueryWithProjectScope('"alpha OR beta"', true)).toBe(
      '"alpha OR beta" project:current',
    );
    expect(projectScopedCodeQuery("alpha OR beta")).toBe(
      "(alpha OR beta) kind:code project:current",
    );
    expect(projectScopedCodeQuery("kind:code alpha OR beta")).toBe(
      "(kind:code alpha OR beta) project:current",
    );
    expect(projectScopedCodeQuery('"alpha OR beta"')).toBe(
      '"alpha OR beta" kind:code project:current',
    );
  });

  it("returns the canonical empty code query when only NOT kind:code remains", () => {
    expect(projectScopedCodeQuery("NOT kind:code")).toBe(
      "kind:code project:current",
    );
    expect(projectScopedCodeQuery("NOT kind:code project:current")).toBe(
      "kind:code project:current",
    );
  });
});
