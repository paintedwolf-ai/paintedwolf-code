/**
 * State of one project must not be shown for another. APP_STATE_SCOPE says which
 * fields those are, its types demand a scope for every field and an empty value for
 * every project field, and this rule keeps the one place that empties them on every
 * path. It does not see a session placed with Object.assign or a computed key, nor
 * project state kept outside AppState.
 */
export default [
  {
    name: "current-session-enters-its-project",
    message: "Place the current session with setDraftSession, which drops the state of the project left behind.",
    files: ["src/**/*.{ts,tsx}"],
    ignores: ["src/store/project-state.ts"],
    syntax: ["AssignmentExpression > MemberExpression.left[property.name='currentSession']"],
    seed: { file: "src/store/app-state.ts", code: `export const open = (draft: { currentSession?: { id: string } }) => { draft.currentSession = { id: "s2" }; };` },
    cases: [
      { file: "src/store/app-state.ts", code: `import { setDraftSession } from "./project-state.ts"; import type { AppState } from "./app-state-model.ts"; export const open = (draft: AppState) => { setDraftSession(draft, draft.currentSession); };`, errors: 0 },
      { file: "src/store/app-state.ts", code: `export const archive = (draft: { currentSession: { archived_at?: string } }) => { draft.currentSession.archived_at = "t"; };`, errors: 0 },
    ],
  },
];
