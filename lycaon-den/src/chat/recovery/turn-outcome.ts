import type { Session, SessionIdleDisposition } from "../../api/types.ts";

const IDLE_DISPOSITION_HAS_OUTCOME = {
  completed: false,
  user_stopped: true,
  turn_error: true,
  interrupted: true,
} as const satisfies Record<SessionIdleDisposition, boolean>;

/** The marker the chat's last turn needs; a completed turn needs none. */
export function turnOutcome(
  session: Pick<Session, "idle_disposition"> | undefined,
): SessionIdleDisposition | undefined {
  const disposition = session?.idle_disposition;
  return disposition && IDLE_DISPOSITION_HAS_OUTCOME[disposition] ? disposition : undefined;
}
