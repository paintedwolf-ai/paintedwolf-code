import { describe, expect, it } from "vitest";
import type { AgentWatch, ProjectWatch, StandingWatch } from "../api/types.ts";
import { projectWatchPayload } from "./project-watch-payload.ts";

const standing = { watch_id: "s" } as StandingWatch;
const agent = { watch_id: "a" } as AgentWatch;
const PAYLOADS = [{}, { standing_watch: standing }, { agent_watch: agent }, { standing_watch: standing, agent_watch: agent }] as const;
const OWNERS = [["person", "standing"], ["session", "agent"], ["job", "agent"], ["future_owner", undefined]] as const;

describe("projectWatchPayload", () => {
  it("routes a row by its declared owner kind and needs that kind's payload", () => {
    for (const [owner, kind] of OWNERS) {
      for (const payload of PAYLOADS) {
        const row = { watch_id: "w", project_id: "p", revision: 1, owner_kind: owner, ...payload } as ProjectWatch;
        const watch = kind === "standing" ? row.standing_watch : kind === "agent" ? row.agent_watch : undefined;
        expect(projectWatchPayload(row)).toEqual(watch ? { kind, watch } : undefined);
      }
    }
  });
});
