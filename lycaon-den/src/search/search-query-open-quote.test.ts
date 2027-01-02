import { describe, expect, it } from "vitest";
import {
  composeQueryWithProjectScope,
  DSL_FIELD_ALLOWLIST,
  projectScopeIsCurrent,
  projectScopedCodeQuery,
  stripProjectScopeToken,
} from "./search-query-model.ts";
import { scanSearchQuery } from "./search-query-syntax.ts";

const ALLOWED = new Set(DSL_FIELD_ALLOWLIST);

describe("composeQueryWithProjectScope with unclosed quotes", () => {
  it.each([
    '"hello world',
    "'single open",
    'path:"src/foo bar',
    '"escaped \\"quote still open',
    "'escaped \\'quote still open",
  ])("places project:current outside unclosed quote %s", (editable) => {
    const composed = composeQueryWithProjectScope(editable, true);
    expect(composed).toBe(`project:current ${editable}`);
    expect(projectScopeIsCurrent(composed)).toBe(true);
    expect(stripProjectScopeToken(composed)).toBe(editable);
  });

  it("groups top-level OR with an open quote so both branches stay scoped without trapping ')' in the quote", () => {
    const composed = composeQueryWithProjectScope('foo OR "bar', true);
    expect(composed).toBe('project:current (foo OR "bar');
    expect(projectScopeIsCurrent(composed)).toBe(true);
    const tokens = scanSearchQuery(composed, ALLOWED);
    expect(tokens.map((t) => [t.kind, t.text])).toEqual([
      ["filter", "project:current"],
      ["lparen", "("],
      ["text", "foo"],
      ["or", "OR"],
      ["text", "bar"],
    ]);

    const codeScoped = projectScopedCodeQuery('foo OR "bar');
    expect(codeScoped).toBe('kind:code project:current (foo OR "bar');
    expect(projectScopeIsCurrent(codeScoped)).toBe(true);
    const codeTokens = scanSearchQuery(codeScoped, ALLOWED);
    expect(codeTokens.map((t) => [t.kind, t.text])).toEqual([
      ["filter", "kind:code"],
      ["filter", "project:current"],
      ["lparen", "("],
      ["text", "foo"],
      ["or", "OR"],
      ["text", "bar"],
    ]);

    const explicitKind = projectScopedCodeQuery('kind:chat foo OR "bar');
    expect(explicitKind).toBe('project:current (kind:chat foo OR "bar');
  });

  it("keeps apostrophes inside words as closed and groups OR around both branches", () => {
    expect(composeQueryWithProjectScope("can OR don't", true)).toBe(
      "(can OR don't) project:current",
    );
    expect(projectScopedCodeQuery("can OR don't")).toBe(
      "(can OR don't) kind:code project:current",
    );
    expect(composeQueryWithProjectScope("don't panic", true)).toBe(
      "don't panic project:current",
    );
    expect(projectScopedCodeQuery("don't panic")).toBe(
      "don't panic kind:code project:current",
    );
  });

  it("places kind:code and project:current outside an unclosed quote in projectScopedCodeQuery", () => {
    const composed = projectScopedCodeQuery('"hello world');
    expect(composed).toBe('kind:code project:current "hello world');
    expect(projectScopeIsCurrent(composed)).toBe(true);
  });

  it("keeps closed quotes in their normal trailing scope order", () => {
    expect(composeQueryWithProjectScope('"hello world"', true)).toBe(
      '"hello world" project:current',
    );
    expect(composeQueryWithProjectScope("'escaped \\'closed'", true)).toBe(
      "'escaped \\'closed' project:current",
    );
  });
});
