import { describe, expect, it } from "vitest";
import type { Session } from "../api/types.ts";
import { createAppStore, INITIAL_APP_STATE } from "./app-state.ts";
import type { AppState, AppStoreActions } from "./app-state-model.ts";
import { enterProject } from "./project-state.ts";

/** The project fields and their empty values, as entering another project leaves them. */
const entered = { stateProjectId: "p1" } as AppState;
enterProject(entered, "p2");
const fields = Object.keys(entered) as (keyof AppState)[];

const chatOf = (projectId: string): Session => ({
  root_session_id: "s2", id: "s2", owner_person_id: "person-1", project_id: projectId,
  mode: "agent", started: true, status: "idle", posture: "build", workspace_path: `/${projectId}`,
  created_at: "t", activity_at: "t", updated_at: "t",
});

function storeOfFirstProject() {
  const read = Object.fromEntries(fields.map((field) => [field, { readFrom: "p1", field }]));
  return createAppStore({ ...INITIAL_APP_STATE, ...read, stateProjectId: "p1" } as unknown as AppState);
}

const openings: Record<string, (actions: AppStoreActions, projectId: string) => void> = {
  "a session that becomes current": (actions, projectId) => actions.setCurrentSession(chatOf(projectId)),
  "a resume that keeps companion state": (actions, projectId) => actions.beginSessionResumeSwitch("s2", projectId),
  "a switch that clears the chat": (actions, projectId) => actions.clearChatForSessionSwitch("*", projectId),
};

describe("project state", () => {
  it.each(Object.keys(openings))("is empty after another project is entered by %s", (opening) => {
    const { state, actions } = storeOfFirstProject();
    openings[opening]!(actions, "p2");
    expect(Object.fromEntries(fields.map((field) => [field, state[field]]))).toEqual(entered);
  });

  it("stays when another chat of the same project opens", () => {
    const { state, actions } = storeOfFirstProject();
    actions.beginSessionResumeSwitch("s2", "p1");
    actions.setCurrentSession(chatOf("p1"));
    for (const field of fields.filter((name) => name !== "stateProjectId")) {
      expect(state[field]).toEqual({ readFrom: "p1", field });
    }
  });
});
