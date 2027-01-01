-- Per-session workflow manifests and the session scaffold vars sidecar.

-- name: UpsertSessionWorkflow :exec
INSERT INTO session_workflows (session_id, workflow_id, version, manifest_yaml, effective_summary_json, created_at, created_by, created_by_person_id, authored_yaml)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(session_id, workflow_id, version) DO UPDATE SET
    manifest_yaml = excluded.manifest_yaml,
    effective_summary_json = excluded.effective_summary_json,
    created_at = excluded.created_at,
    created_by = excluded.created_by,
    created_by_person_id = excluded.created_by_person_id,
    authored_yaml = excluded.authored_yaml;

-- name: DeleteSessionWorkflow :execrows
DELETE FROM session_workflows
WHERE session_id = ? AND workflow_id = ? AND version = ?;

-- name: ListSessionWorkflows :many
SELECT session_id, workflow_id, version, manifest_yaml, effective_summary_json, created_at, created_by, created_by_person_id, authored_yaml
FROM session_workflows
WHERE session_id = ?
ORDER BY workflow_id ASC, version DESC;

-- name: GetSessionWorkflow :one
SELECT session_id, workflow_id, version, manifest_yaml, effective_summary_json, created_at, created_by, created_by_person_id, authored_yaml
FROM session_workflows
WHERE session_id = ? AND workflow_id = ? AND version = ?;

-- name: GetSessionScaffoldVars :one
SELECT vars_json FROM session_workflow_scaffold WHERE session_id = ?;

-- name: UpsertSessionScaffoldVars :exec
INSERT INTO session_workflow_scaffold (session_id, vars_json, updated_at)
VALUES (?, ?, ?)
ON CONFLICT(session_id) DO UPDATE SET
    vars_json = excluded.vars_json,
    updated_at = excluded.updated_at;

-- name: ListSessionsWaitingForBlueprint :many
SELECT scaffold.session_id
FROM session_workflow_scaffold AS scaffold
JOIN sessions ON sessions.id = scaffold.session_id
WHERE sessions.project_id = sqlc.arg(project_id)
  AND CASE WHEN json_valid(scaffold.vars_json) THEN json_extract(scaffold.vars_json, CAST(sqlc.arg(field) AS TEXT)) END = CAST(sqlc.arg(path) AS TEXT)
ORDER BY scaffold.session_id;

-- name: ListUnfinishedBlueprintLaunches :many
-- A started workflow, a message or a prompt still to be written shows that the
-- chat is in use.
SELECT scaffold.session_id
FROM session_workflow_scaffold AS scaffold
WHERE json_extract(NULLIF(scaffold.vars_json, ''), CAST(sqlc.arg(marker_path) AS TEXT)) = 1
  AND NOT EXISTS (SELECT 1 FROM workflow_runs AS run WHERE run.session_id = scaffold.session_id)
  AND NOT EXISTS (SELECT 1 FROM messages AS message WHERE message.session_id = scaffold.session_id)
  AND NOT EXISTS (SELECT 1 FROM prompt_submissions AS prompt WHERE prompt.session_id = scaffold.session_id)
ORDER BY scaffold.session_id;

-- name: SaveRunManifest :exec
INSERT INTO workflow_run_manifests (run_id, manifest_yaml) VALUES (?, ?);

-- name: GetRunManifest :one
SELECT manifest_yaml FROM workflow_run_manifests WHERE run_id = ?;

-- name: DeletePublishedWorkflowDraft :exec
DELETE FROM session_workflows
WHERE session_id = ? AND workflow_id = ? AND version = ?
  AND manifest_yaml = ? AND authored_yaml = ? AND created_at = ?;
