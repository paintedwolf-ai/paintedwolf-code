import { describe, expect, it } from "vitest";
import type { SearchReplaceFilePreview } from "../api/types.ts";
import {
  countHunksByContext,
  initReplaceSelection,
  reconcileReplaceSelection,
  replaceSearchScopeKey,
  replaceSelectionCounts,
  selectionToApplyFiles,
  setHunksCheckedByContext,
  setReplaceFileCollapsed,
  toggleReplaceFile,
  toggleReplaceHunk,
} from "./search-replace-selection.ts";

const preview: SearchReplaceFilePreview[] = [
  {
    root_id: "r1",
    path: "a.ts",
    sha256: "aa",
    hunks: [
      { line: 1, end_line: 1, before: "a", after: "A", context: "code" as const },
      { line: 2, end_line: 2, before: "b", after: "B", context: "code" as const },
    ],
  },
  {
    root_id: "r1",
    path: "b.ts",
    sha256: "bb",
    hunks: [{ line: 3, end_line: 3, before: "c", after: "C", context: "code" as const }],
  },
];

describe("search-replace-selection", () => {
  it("checks every file and hunk by default", () => {
    const sel = initReplaceSelection(preview);
    expect(replaceSelectionCounts(sel)).toEqual({ matches: 3, files: 2 });
    expect(selectionToApplyFiles(sel)).toHaveLength(2);
  });

  it("unchecking a file clears its hunks", () => {
    let sel = initReplaceSelection(preview);
    sel = toggleReplaceFile(sel, 0, false);
    expect(replaceSelectionCounts(sel)).toEqual({ matches: 1, files: 1 });
    expect(selectionToApplyFiles(sel)[0]?.path).toBe("b.ts");
  });

  it("unchecking the last hunk unchecks the file", () => {
    let sel = initReplaceSelection(preview);
    sel = toggleReplaceHunk(sel, 1, 0, false);
    expect(sel.files[1]?.checked).toBe(false);
    expect(replaceSelectionCounts(sel)).toEqual({ matches: 2, files: 1 });
  });

  it("truncated apply-all gate uses zero when nothing selected", () => {
    let sel = initReplaceSelection(preview);
    sel = toggleReplaceFile(sel, 0, false);
    sel = toggleReplaceFile(sel, 1, false);
    expect(replaceSelectionCounts(sel).matches).toBe(0);
    expect(selectionToApplyFiles(sel)).toEqual([]);
  });
});

describe("context-class selection", () => {
  const mixed: SearchReplaceFilePreview[] = [
    {
      root_id: "r1",
      path: "a.ts",
      sha256: "aa",
      hunks: [
        { line: 1, end_line: 1, before: "code", after: "CODE", context: "code" as const },
        {
          line: 2,
          end_line: 2,
          before: "// note",
          after: "// NOTE",
          context: "comment_or_string" as const,
        },
      ],
    },
    {
      root_id: "r1",
      path: "b.ts",
      sha256: "bb",
      hunks: [
        {
          line: 3,
          end_line: 4,
          before: "\"multi\nline\"",
          after: "\"MULTI\nline\"",
          context: "comment_or_string" as const,
        },
      ],
    },
  ];

  it("counts hunks by context", () => {
    expect(countHunksByContext(mixed, "comment_or_string")).toBe(2);
    expect(countHunksByContext(mixed, "code")).toBe(1);
  });

  it("unchecks a context class across files, keeping code checked", () => {
    const sel = initReplaceSelection(mixed);
    const next = setHunksCheckedByContext(
      sel,
      mixed,
      "comment_or_string",
      false,
    );
    expect(next.files[0]!.hunks).toEqual([true, false]);
    expect(next.files[0]!.checked).toBe(true);
    expect(next.files[1]!.hunks).toEqual([false]);
    expect(next.files[1]!.checked).toBe(false);
    expect(replaceSelectionCounts(next)).toEqual({ matches: 1, files: 1 });
  });
});

describe("reconcileReplaceSelection", () => {
  const makePreview = (
    path: string,
    hunks: Array<{ before: string; after: string; line?: number }>,
  ): SearchReplaceFilePreview => ({
    root_id: "root",
    path,
    sha256: "sha-" + path,
    hunks: hunks.map((h, i) => ({
      line: h.line ?? i + 1,
      end_line: h.line ?? i + 1,
      before: h.before,
      after: h.after,
      context: "code",
    })),
  });

  it("keeps unchecked hunks across a preview re-run", () => {
    const first = [makePreview("a.ts", [
      { before: "one", after: "ONE" },
      { before: "two", after: "TWO" },
    ])];
    const selection = {
      files: [{
        rootId: "root", path: "a.ts", sha256: "sha-a.ts",
        checked: true, collapsed: true, hunks: [true, false],
      }],
    };
    // Line numbers shift after an edit above; content anchors identity.
    const second = [makePreview("a.ts", [
      { before: "one", after: "ONE", line: 5 },
      { before: "two", after: "TWO", line: 6 },
      { before: "three", after: "THREE", line: 7 },
    ])];
    const next = reconcileReplaceSelection(selection, first, second);
    expect(next.files[0]?.hunks).toEqual([true, false, true]);
    expect(next.files[0]?.collapsed).toBe(true);
  });

  it("initializes fresh when there is no prior selection", () => {
    const files = [makePreview("a.ts", [{ before: "x", after: "y" }])];
    expect(reconcileReplaceSelection(null, [], files).files[0]?.hunks).toEqual([
      true,
    ]);
  });

  it("preserves collapsed file and non-first hunk exclusions on replacement-only edits", () => {
    const first: SearchReplaceFilePreview[] = [
      makePreview("a.ts", [{ before: "const a = foo;", after: "const a = bar;", line: 1 }]),
      makePreview("b.ts", [
        { before: "const b1 = foo;", after: "const b1 = bar;", line: 2 },
        { before: "const b2 = foo;", after: "const b2 = bar;", line: 6 },
      ]),
    ];
    let sel = initReplaceSelection(first);
    sel = toggleReplaceFile(sel, 0, false);
    sel = setReplaceFileCollapsed(sel, 0, true);
    sel = toggleReplaceHunk(sel, 1, 1, false);

    const second: SearchReplaceFilePreview[] = [
      makePreview("a.ts", [{ before: "const a = foo;", after: "const a = baz;", line: 1 }]),
      makePreview("b.ts", [
        { before: "const b1 = foo;", after: "const b1 = baz;", line: 2 },
        { before: "const b2 = foo;", after: "const b2 = baz;", line: 6 },
      ]),
    ];
    const next = reconcileReplaceSelection(sel, first, second);
    expect(next.files[0]).toMatchObject({ checked: false, collapsed: true, hunks: [false] });
    expect(next.files[1]).toMatchObject({ checked: true, collapsed: false, hunks: [true, false] });
    expect(selectionToApplyFiles(next)).toEqual([
      { root_id: "root", path: "b.ts", sha256: "sha-b.ts", hunks: [0] },
    ]);
  });

  it("resets fresh when search scope parameters change", () => {
    const first = [makePreview("a.ts", [{ before: "foo", after: "bar" }])];
    const sel = setReplaceFileCollapsed(toggleReplaceFile(initReplaceSelection(first), 0, false), 0, true);
    const keyA = replaceSearchScopeKey({ query: "foo", replacement: "bar", origin_project_id: "p1" });
    const keyB = replaceSearchScopeKey({ query: "foo", replacement: "baz", origin_project_id: "p1" });
    const keyProjectChange = replaceSearchScopeKey({ query: "foo", replacement: "bar", origin_project_id: "p2" });
    expect(keyA).toBe(keyB);
    expect(keyA).not.toBe(keyProjectChange);

    const next = reconcileReplaceSelection(sel, first, first, { scopeChanged: true });
    expect(next.files[0]).toMatchObject({ checked: true, collapsed: false, hunks: [true] });
  });

  it("reopens visibly and keeps uncertain hunks unselected when changed source has ambiguous mapping and prior exclusions", () => {
    const first: SearchReplaceFilePreview[] = [
      {
        root_id: "root",
        path: "ambig.ts",
        sha256: "sha-v1",
        hunks: [
          { line: 1, end_line: 1, before: "const keep = foo;", after: "const keep = bar;", context: "code" },
          { line: 3, end_line: 3, before: "const dup = foo;", after: "const dup = bar;", context: "code" },
          { line: 7, end_line: 7, before: "const dup = foo;", after: "const dup = bar;", context: "code" },
        ],
      },
    ];
    let sel = initReplaceSelection(first);
    sel = toggleReplaceHunk(sel, 0, 2, false);
    sel = setReplaceFileCollapsed(sel, 0, true);

    const second: SearchReplaceFilePreview[] = [
      {
        root_id: "root",
        path: "ambig.ts",
        sha256: "sha-v2",
        hunks: [
          { line: 1, end_line: 1, before: "const keep = foo;", after: "const keep = bar;", context: "code" },
          { line: 2, end_line: 2, before: "const dup = foo;", after: "const dup = bar;", context: "code" },
          { line: 4, end_line: 4, before: "const dup = foo;", after: "const dup = bar;", context: "code" },
          { line: 8, end_line: 8, before: "const dup = foo;", after: "const dup = bar;", context: "code" },
        ],
      },
    ];
    const next = reconcileReplaceSelection(sel, first, second);
    expect(next.files[0]?.collapsed).toBe(false);
    // Unique hunk stays true; ambiguous duplicate hunks stay unselected pending deliberate re-selection.
    expect(next.files[0]?.hunks).toEqual([true, false, false, false]);
    expect(selectionToApplyFiles(next)).toEqual([
      { root_id: "root", path: "ambig.ts", sha256: "sha-v2", hunks: [0] },
    ]);
  });

  it("isolates identical relative paths across distinct roots and emits exact zero-based hunk indices", () => {
    const first: SearchReplaceFilePreview[] = [
      {
        root_id: "root-1",
        path: "src/shared.ts",
        sha256: "sha-1",
        hunks: [
          { line: 1, end_line: 1, before: "a foo", after: "a bar", context: "code" },
          { line: 2, end_line: 2, before: "b foo", after: "b bar", context: "code" },
          { line: 3, end_line: 3, before: "c foo", after: "c bar", context: "code" },
        ],
      },
      {
        root_id: "root-2",
        path: "src/shared.ts",
        sha256: "sha-2",
        hunks: [{ line: 1, end_line: 1, before: "d foo", after: "d bar", context: "code" }],
      },
    ];
    let sel = initReplaceSelection(first);
    sel = toggleReplaceHunk(sel, 0, 0, false);
    sel = toggleReplaceHunk(sel, 0, 1, false);
    sel = toggleReplaceFile(sel, 1, false);

    // Reversed preview order with replacement-only edit preserves root-scoped exclusions.
    const second: SearchReplaceFilePreview[] = [
      { ...first[1]!, hunks: [{ line: 1, end_line: 1, before: "d foo", after: "d baz", context: "code" }] },
      {
        ...first[0]!,
        hunks: [
          { line: 1, end_line: 1, before: "a foo", after: "a baz", context: "code" },
          { line: 2, end_line: 2, before: "b foo", after: "b baz", context: "code" },
          { line: 3, end_line: 3, before: "c foo", after: "c baz", context: "code" },
        ],
      },
    ];
    const next = reconcileReplaceSelection(sel, first, second);
    expect(selectionToApplyFiles(next)).toEqual([
      { root_id: "root-1", path: "src/shared.ts", sha256: "sha-1", hunks: [2] },
    ]);
  });

  it("keeps an excluded match unchecked after a truncated preview hides it and a wider preview restores it", () => {
    const full = [
      makePreview("a.ts", [
        { before: "const x = foo;", after: "const x = bar;", line: 1 },
        { before: "const y = foo;", after: "const y = bar;", line: 5 },
        { before: "const z = foo;", after: "const z = bar;", line: 9 },
      ]),
    ];
    let sel = initReplaceSelection(full);
    sel = toggleReplaceHunk(sel, 0, 2, false);

    // Preview is truncated to the first two hunks (hunk at line 9 is temporarily cut off).
    const truncated = [
      makePreview("a.ts", [
        { before: "const x = foo;", after: "const x = bar;", line: 1 },
        { before: "const y = foo;", after: "const y = bar;", line: 5 },
      ]),
    ];
    const afterTruncate = reconcileReplaceSelection(sel, full, truncated);
    expect(afterTruncate.files[0]?.hunks).toEqual([true, true]);

    // Preview widens back to include the third hunk; the prior exclusion must still hold.
    const afterWiden = reconcileReplaceSelection(afterTruncate, truncated, full);
    expect(afterWiden.files[0]?.hunks).toEqual([true, true, false]);

    // Changing the search scope clears remembered exclusions.
    const afterScopeChange = reconcileReplaceSelection(afterTruncate, truncated, full, { scopeChanged: true });
    expect(afterScopeChange.files[0]?.hunks).toEqual([true, true, true]);
  });
});
