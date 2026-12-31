import { describe, expect, it } from "vitest";
import type { ApprovalGrant, ApprovalSubject } from "../../api/types.ts";
import { allApprovalGrantCategories } from "../../api/enum-registries.ts";
import {
  expiredGrants,
  filterApprovalGrants,
  formatGrantExpiry,
  GRANT_CATEGORY_ORDER,
  grantCategoryFilterOptions,
  groupApprovalGrants,
  hasElevatedEffects,
  projectApprovalGrants,
  projectAskQuiets,
  savedApprovalRowView,
  unavailableGrants,
} from "./approval-grants-model.ts";
import { pathScopeLabel } from "./approvals-copy.ts";
import { GRANT_KIND_LABELS } from "./saved-approvals-copy.ts";

function defaultSubject(label: string, kind: ApprovalSubject["kind"] = "action"): ApprovalSubject {
  return { kind, title: label, targets: [{ kind: "action", label }] };
}

function defaultReach(overrides: Partial<ApprovalGrant>): ApprovalGrant["reach"] {
  if (overrides.reach) return overrides.reach;
  const scope = overrides.scope ?? "project";
  if (scope === "chat") return "chat";
  if (scope === "project") return "project";
  return overrides.project_id ? "project" : "all_projects";
}

function grant(overrides: Partial<ApprovalGrant> & { id: string }): ApprovalGrant {
  return {
    title: overrides.title ?? "Grant",
    scope: overrides.scope ?? "project",
    reach: defaultReach(overrides),
    category: overrides.category ?? "tool",
    subject: overrides.subject ?? defaultSubject("read"),
    coverage: overrides.coverage ?? "the read tool",
    granted_at: overrides.granted_at ?? "2026-01-01T00:00:00Z",
    expires_when: overrides.expires_when ?? "in 7 days",
    reask_when: overrides.reask_when ?? "the project changes",
    ...overrides,
  };
}

describe("grant kind coverage of the wire enum", () => {
  // Union-typed arrays do not enforce exhaustive category coverage.
  it("orders and labels every lease category", () => {
    const ordered = new Set<string>(GRANT_CATEGORY_ORDER);
    for (const category of allApprovalGrantCategories()) {
      expect(ordered.has(category), `no chip order for ${category}`).toBe(true);
      expect(
        GRANT_KIND_LABELS[category]?.length ?? 0,
        `no product label for ${category}`,
      ).toBeGreaterThan(0);
    }
    expect(GRANT_CATEGORY_ORDER.length).toBe(ordered.size);
    expect(ordered.size).toBe(allApprovalGrantCategories().length);
  });
});

describe("project approval inventory", () => {
  it("includes only the current chat, this project, applicable device leases, and host-selected workers", () => {
    const rows = [
      grant({ id: "chat", scope: "chat", chat_session_id: "current" }),
      grant({ id: "worker", scope: "chat", chat_session_id: "worker" }),
      grant({ id: "other-chat", scope: "chat", chat_session_id: "other" }),
      grant({ id: "project", scope: "project", project_id: "current-project" }),
      grant({ id: "other-project", scope: "project", project_id: "other-project" }),
      grant({ id: "device", scope: "device" }),
      grant({ id: "project-device", scope: "device", project_id: "current-project" }),
      grant({ id: "other-project-device", scope: "device", project_id: "other-project" }),
    ];
    expect(projectApprovalGrants(rows, "current-project", "current", new Set(["worker"]))
      .map((row) => row.id)).toEqual(["chat", "worker", "project", "device", "project-device"]);
    expect(projectApprovalGrants(rows, "current-project", undefined, new Set())
      .map((row) => row.id)).toEqual(["project", "device", "project-device"]);
  });

  it("includes host-selected worker quiets without showing unrelated chats", () => {
    const quiets = [
      { id: "quiet_chat", chat_session_id: "current" },
      { id: "quiet_worker", chat_session_id: "worker" },
      { id: "quiet_other", chat_session_id: "other" },
    ].map((row) => ({ ...row, key: "gate", label: "Quieted ask", suppressed: 0, created_at: "2026-01-01T00:00:00Z" }));
    expect(projectAskQuiets(quiets, "current", new Set(["quiet_worker"])).map((row) => row.id))
      .toEqual(["quiet_chat", "quiet_worker"]);
  });

  it("uses only the host's elevated-effect field to classify priority rows", () => {
    expect(hasElevatedEffects(grant({ id: "ordinary", title: "Host execution" }))).toBe(false);
    expect(hasElevatedEffects(grant({ id: "elevated", elevated_effects: ["host_execution"] }))).toBe(true);
  });

  it("lists a cross-project device approval from project A in project B as valid everywhere, while hiding project-bound device approvals from A", () => {
    const resourceFromA = grant({
      id: "host-resource-from-a",
      scope: "device",
      reach: "all_projects",
      category: "host_resource",
      project_id: "project-a",
      project_dir: "/work/project-a",
      subject: {
        kind: "action",
        title: "Host access",
        targets: [{ kind: "host_resource", label: "audio.input" }],
      },
    });
    const hostBoundToA = grant({
      id: "host-bound-to-a",
      scope: "device",
      reach: "project",
      category: "host",
      project_id: "project-a",
      // Absent project_dir exercises the old project_id vs project_dir mismatch.
      subject: {
        kind: "destination_set",
        title: "api.example.com",
        targets: [{ kind: "destination", label: "api.example.com" }],
      },
    });

    expect(
      projectApprovalGrants([resourceFromA, hostBoundToA], "project-b", undefined, new Set())
        .map((row) => row.id),
    ).toEqual(["host-resource-from-a"]);

    const resourceView = savedApprovalRowView(resourceFromA);
    expect(resourceView.scope).toBe("Device · Other chats may use this");
    expect(resourceView.allows).toContain("Every project");
    expect(resourceView.allows).not.toContain("This project only");

    const boundView = savedApprovalRowView(hostBoundToA);
    expect(boundView.scope).toBe("Device · This project only");
    expect(boundView.allows).toContain("This project only");
    expect(boundView.allows).not.toContain("Every project");
  });
});

describe("grantCategoryFilterOptions", () => {
  it("derives chips from present rows only, with counts and the all sentinel", () => {
    const rows = [
      grant({ id: "a", category: "tool" }),
      grant({ id: "b", category: "tool" }),
      grant({
        id: "c",
        category: "socket_path",
        subject: {
          kind: "socket_set",
          title: "/tmp/x.sock",
          targets: [{ kind: "socket", label: "/tmp/x.sock", details: { approved_path: "/tmp/x.sock", resolved_path: "/tmp/x.sock" } }],
        },
      }),
    ];
    expect(grantCategoryFilterOptions(rows)).toEqual([
      { id: "all", count: 3 },
      { id: "socket_path", count: 1 },
      { id: "tool", count: 2 },
    ]);
  });

  it("offers only the all chip for an empty list", () => {
    expect(grantCategoryFilterOptions([])).toEqual([{ id: "all", count: 0 }]);
  });
});

describe("filterApprovalGrants", () => {
  const rows: ApprovalGrant[] = [
    grant({ id: "a", title: "Allow read for this project", category: "tool" }),
    grant({
      id: "b",
      title: "Write root /tmp/gone",
      category: "path",
      subject: {
        kind: "path_access",
        title: "/tmp/gone",
        summary: "everything in",
        targets: [{ kind: "path", label: "/tmp/gone", details: { path: "/tmp/gone", access: "write", tree: true } }],
      },
      unavailable: true,
    }),
    grant({
      id: "c",
      title: "Planned verification calls",
      category: "action_set",
      subject: {
        kind: "action_set",
        title: "2 approved commands",
        targets: [{ kind: "action_set", label: "2 approved commands", details: { action_count: 2, digest: "sha256-detail-needle" } }],
      },
    }),
    grant({
      id: "d",
      title: "Host resources",
      category: "host_resource",
      subject: {
        kind: "action",
        title: "screen.capture, audio.input",
        targets: [
          { kind: "host_resource", label: "screen.capture" },
          { kind: "host_resource", label: "audio.input" },
        ],
      },
    }),
    grant({
      id: "e",
      title: "Chat lease",
      scope: "chat",
      session_title: "Wire LocalStack into the harness",
    }),
  ];

  it("matches search across title, subject, category, and structured details", () => {
    expect(filterApprovalGrants(rows, "write", "all").map((g) => g.id)).toEqual(["b"]);
    expect(filterApprovalGrants(rows, "/tmp/gone", "all").map((g) => g.id)).toEqual(["b"]);
    expect(filterApprovalGrants(rows, "verification", "all").map((g) => g.id)).toEqual(["c"]);
    expect(filterApprovalGrants(rows, "audio.input", "all").map((g) => g.id)).toEqual(["d"]);
    expect(filterApprovalGrants(rows, "localstack", "all").map((g) => g.id)).toEqual(["e"]);
    expect(filterApprovalGrants(rows, "sha256-detail-needle", "all").map((g) => g.id)).toEqual(["c"]);
  });

  it("filters by category", () => {
    expect(filterApprovalGrants(rows, "", "action_set").map((g) => g.id)).toEqual(["c"]);
    expect(filterApprovalGrants(rows, "", "path").map((g) => g.id)).toEqual(["b"]);
  });
});

describe("savedApprovalRowView property over every wire ApprovalGrantCategory", () => {
  const SEED = 0x55413039;

  function mulberry32(seed: number): () => number {
    let state = seed >>> 0;
    return () => {
      state = (state + 0x6d2b79f5) >>> 0;
      let t = Math.imul(state ^ (state >>> 15), 1 | state);
      t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
      return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
    };
  }

  function nextToken(rng: () => number, prefix: string): string {
    return `${prefix}-${Math.floor(rng() * 1_000_000).toString(36)}`;
  }

  it("preserves host subject.title, produces a non-empty allows line, and surfaces command_summary only when sent", () => {
    const rng = mulberry32(SEED);
    const scopes: readonly ApprovalGrant["scope"][] = ["chat", "project", "device"];
    const trialsPerCategory = 6;

    const categories = allApprovalGrantCategories();
    expect(categories.length).toBeGreaterThan(0);

    for (const category of categories) {
      for (let trial = 0; trial < trialsPerCategory; trial++) {
        const scope = scopes[trial % scopes.length]!;
        const withCommand = trial % 2 === 0;
        const commandSummary = withCommand
          ? `cmd-${nextToken(rng, category)} --flag ${nextToken(rng, "arg")}`
          : undefined;
        const title =
          category === "path" || category === "socket_path"
            ? `/${nextToken(rng, "dir")}/${nextToken(rng, "entry")}`
            : nextToken(rng, `subj-${category}`);
        const summary = nextToken(rng, "summary");
        const coverage = trial % 3 === 0 ? "" : nextToken(rng, "cov");

        const details: Record<string, unknown> = {};
        if (commandSummary !== undefined) {
          details.command_summary = commandSummary;
        }
        let targetKind: ApprovalGrant["subject"]["targets"][number]["kind"] = "action";
        if (category === "path") {
          targetKind = "path";
          details.path = title;
          details.access = trial % 2 === 0 ? "write" : "read";
          details.tree = trial % 3 === 0;
        } else if (category === "socket_path") {
          targetKind = "socket";
          details.approved_path = title;
          if (trial % 2 === 1) {
            details.resolved_path = `/private${title}`;
          }
        } else if (category === "host") {
          targetKind = "destination";
          details.pattern = title;
          details.port = trial % 2 === 0 ? 0 : 443;
        } else if (category === "local_port") {
          targetKind = "local_port";
          details.any_port = trial % 3 === 0;
          details.port = details.any_port ? 0 : 10000 + Math.floor(rng() * 50000);
          details.listen = trial % 2 === 0;
          details.connect = trial % 2 === 1 || trial % 3 === 0;
        } else if (category === "action_set") {
          targetKind = "action_set";
          details.action_count = 1 + (trial % 4);
        } else if (category === "secret" || category === "secret_redact") {
          targetKind = "secret";
        } else if (category === "host_resource") {
          targetKind = "host_resource";
        }

        const generated = grant({
          id: `prop-${category}-${trial}`,
          category,
          scope,
          coverage,
          subject: {
            kind: "action",
            title,
            summary,
            targets: [{ kind: targetKind, label: title, details }],
          },
        });

        const row = savedApprovalRowView(generated);
        const ctx = `seed=0x${SEED.toString(16)} category=${category} trial=${trial} scope=${scope} withCommand=${withCommand}`;
        expect(row.subject, ctx).toBe(title);
        expect(row.allows.trim().length, ctx).toBeGreaterThan(0);
        expect(row.secondary, ctx).toBe(commandSummary);
      }
    }
  });
});

describe("groupApprovalGrants", () => {
  it("groups chat rows per chat, then projects by dir, then device", () => {
    const rows: ApprovalGrant[] = [
      grant({ id: "dev1", scope: "device", granted_at: "2026-01-05T00:00:00Z" }),
      grant({
        id: "t1",
        scope: "chat",
        chat_session_id: "sess-1",
        session_title: "Chat one",
        granted_at: "2026-01-02T00:00:00Z",
      }),
      grant({
        id: "t2",
        scope: "chat",
        chat_session_id: "sess-2",
        session_title: "Chat two",
        granted_at: "2026-01-04T00:00:00Z",
      }),
      grant({
        id: "p1",
        scope: "project",
        project_id: "proj-b",
        project_dir: "/b/project",
        granted_at: "2026-01-01T00:00:00Z",
      }),
      grant({
        id: "p2",
        scope: "project",
        project_id: "proj-a",
        project_dir: "/a/project",
        granted_at: "2026-01-03T00:00:00Z",
      }),
      grant({
        id: "t3",
        scope: "chat",
        chat_session_id: "sess-1",
        granted_at: "2026-01-06T00:00:00Z",
      }),
    ];
    const groups = groupApprovalGrants(rows);
    expect(
      groups.map((g) => ({
        kind: g.kind,
        ids: g.grants.map((row) => row.id),
      })),
    ).toEqual([
      { kind: "chat", ids: ["t3", "t1"] },
      { kind: "chat", ids: ["t2"] },
      { kind: "project", ids: ["p2"] },
      { kind: "project", ids: ["p1"] },
      { kind: "device", ids: ["dev1"] },
    ]);
    const first = groups[0]!;
    expect(first.kind === "chat" && first.sessionId).toBe("sess-1");
    // The title survives even when the newest row lacks one.
    expect(first.kind === "chat" && first.sessionTitle).toBe("Chat one");
  });

  it("keeps one band per project when its folder changed between grants", () => {
    const groups = groupApprovalGrants([
      grant({
        id: "before",
        scope: "project",
        project_id: "proj-1",
        project_dir: "/old/place",
        granted_at: "2026-01-01T00:00:00Z",
      }),
      grant({
        id: "after",
        scope: "project",
        project_id: "proj-1",
        project_dir: "/new/place",
        granted_at: "2026-01-02T00:00:00Z",
      }),
    ]);
    expect(groups).toHaveLength(1);
    const band = groups[0]!;
    expect(band.kind === "project" && band.projectId).toBe("proj-1");
    expect(band.grants.map((row) => row.id)).toEqual(["after", "before"]);
  });

  it("keeps folderless projects apart", () => {
    const groups = groupApprovalGrants([
      grant({ id: "a", scope: "project", project_id: "proj-a" }),
      grant({ id: "b", scope: "project", project_id: "proj-b" }),
    ]);
    expect(groups.map((g) => g.kind === "project" && g.projectId)).toEqual([
      "proj-a",
      "proj-b",
    ]);
    expect(groups.every((g) => g.kind === "project" && g.projectDir === "")).toBe(
      true,
    );
  });
});

describe("row state helpers", () => {
  const rows: ApprovalGrant[] = [
    grant({ id: "ok" }),
    grant({ id: "gone", unavailable: true }),
    grant({ id: "old", expired: true, expires_at: "2026-01-01T00:00:00Z" }),
  ];

  it("lists unavailable grants", () => {
    expect(unavailableGrants(rows).map((g) => g.id)).toEqual(["gone"]);
  });

  it("lists expired grants", () => {
    expect(expiredGrants(rows).map((g) => g.id)).toEqual(["old"]);
  });
});

describe("formatGrantExpiry", () => {
  const now = Date.parse("2026-08-04T12:00:00Z");
  const iso = (offsetMinutes: number) =>
    new Date(now + offsetMinutes * 60_000).toISOString();

  it("counts down near-term expiries — the hour rung never reads as wall-clock", () => {
    expect(formatGrantExpiry(iso(54), now)).toBe("in 54 min");
    expect(formatGrantExpiry(iso(60), now)).toBe("in 1 h");
    expect(formatGrantExpiry(iso(85), now)).toBe("in 1 h 25 min");
  });

  it("uses the absolute date once expiry is days out", () => {
    expect(formatGrantExpiry(iso(7 * 24 * 60), now)).not.toContain("in ");
  });

  it("falls back to the absolute date when already past — the badge carries state", () => {
    expect(formatGrantExpiry(iso(-5), now)).not.toContain("in ");
  });

  it("returns a dash for malformed timestamps", () => {
    expect(formatGrantExpiry("not-a-date", now)).toBe("—");
  });
});

describe("savedApprovalRowView for path grants", () => {
  const stored = "/tmp/shared-cache";
  const resolved = "/private/tmp/shared-cache";
  const row = (details: Record<string, unknown>, summary = "") =>
    savedApprovalRowView(
      grant({
        id: "path",
        scope: "project",
        category: "path",
        subject: {
          kind: "path_access",
          title: stored,
          summary,
          targets: [{ kind: "path", label: stored, details: { access: "read", ...details } }],
        },
      }),
    );

  it("names the place a stored path leads to only when it is another place", () => {
    const other = row({ path: stored, resolved_path: resolved, tree: true });
    expect(other.subject).toBe(stored);
    expect(other.allows).toContain(resolved);
    const same = row({ path: stored, tree: true });
    expect(row({ path: stored, resolved_path: stored, tree: true }).allows).toBe(same.allows);
    expect(row({ tree: true }).subject).toBe(stored);
  });

  it("states how much a grant covers from its stored facts, never from its summary", () => {
    const expectedPhrases: Array<[boolean, string]> = [
      [true, "everything in shared-cache/"],
      [false, "shared-cache only"],
    ];
    for (const tree of [true, false, undefined]) {
      const plain = row({ path: stored, tree });
      expect(row({ path: stored, tree }, "everything in shared-cache/").allows).toBe(plain.allows);
      for (const [covered, words] of expectedPhrases) {
        expect(pathScopeLabel(stored, covered)).toBe(words);
        expect(plain.allows.includes(words), `tree=${tree} covered=${covered}`).toBe(tree === covered);
      }
    }
  });
});
