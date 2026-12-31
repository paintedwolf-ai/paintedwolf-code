import { describe, expect, it } from "vitest";
import {
  composeQueryWithProjectScope,
  projectScopeIsCurrent,
  projectScopedCodeQuery,
  stripProjectScopeToken,
} from "./search-query-model.ts";

describe("composeQueryWithProjectScope with unclosed quotes", () => {
  it.each([
    '"hello world',
    "'single open",
    'path:"src/foo bar',
    '"escaped \\"quote still open',
  ])("places project:current outside unclosed quote %s", (editable) => {
    const composed = composeQueryWithProjectScope(editable, true);
    expect(composed).toBe(`project:current ${editable}`);
    expect(projectScopeIsCurrent(composed)).toBe(true);
    expect(stripProjectScopeToken(composed)).toBe(editable);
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
  });
});
