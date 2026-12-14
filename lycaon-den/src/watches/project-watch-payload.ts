import type { AgentWatch, ProjectWatch, StandingWatch } from "../api/types.ts";

type ProjectWatchPayloadKind = "standing" | "agent";

// The host makes every person-owned watch a standing watch and every session- or job-owned watch an agent watch.
const PAYLOAD_KIND_BY_OWNER = {
  person: "standing",
  session: "agent",
  job: "agent",
} as const satisfies Record<ProjectWatch["owner_kind"], ProjectWatchPayloadKind>;

export type ProjectWatchPayload =
  | { kind: "standing"; watch: StandingWatch }
  | { kind: "agent"; watch: AgentWatch };

/** Selects the watch by owner kind. An unknown kind or missing payload yields undefined. */
export function projectWatchPayload(row: ProjectWatch): ProjectWatchPayload | undefined {
  if (!Object.hasOwn(PAYLOAD_KIND_BY_OWNER, row.owner_kind)) return undefined;
  switch (PAYLOAD_KIND_BY_OWNER[row.owner_kind]) {
    case "standing":
      return row.standing_watch ? { kind: "standing", watch: row.standing_watch } : undefined;
    case "agent":
      return row.agent_watch ? { kind: "agent", watch: row.agent_watch } : undefined;
  }
}
