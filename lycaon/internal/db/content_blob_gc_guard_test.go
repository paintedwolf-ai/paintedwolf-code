package db

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

const gcGuardSha = "aa11bb22cc33dd44ee55ff6677889900aa11bb22cc33dd44ee55ff6677889900"

func seedContentBlobObject(t *testing.T, database Handle, projectID, sha string) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `
INSERT INTO content_blob_objects (project_id, sha256, byte_size, stored_size, created_at)
VALUES (?, ?, 10, 8, '2026-08-26T00:00:00Z')`, projectID, sha)
	testutil.FailErr(t, "insert content blob object", err)
}

func seedEvidenceRecordCiting(t *testing.T, database Handle, sessionID, projectID, sha string) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `
INSERT INTO evidence_records (session_id, project_id, handle, ordinal, kind, content_blob_sha256)
VALUES (?, ?, 'read#1', 1, 'read', ?)`, sessionID, projectID, sha)
	testutil.FailErr(t, "insert evidence record", err)
}

func seedModelOutputCiting(t *testing.T, database Handle, sessionID, projectID, sha string) {
	t.Helper()
	const at = "2026-08-26T00:00:00Z"
	turnID := "turn-" + sessionID
	attemptID := "attempt-" + sessionID
	_, err := database.ExecContext(t.Context(), `
INSERT INTO turns (id, session_id, project_id, origin, input_json, status, revision, active_attempt_id, created_at, updated_at, progressed_at)
VALUES (?, ?, ?, 'user', '{}', 'running', 1, ?, ?, ?, ?)`,
		turnID, sessionID, projectID, attemptID, at, at, at)
	testutil.FailErr(t, "insert turn", err)
	_, err = database.ExecContext(t.Context(), `
INSERT INTO turn_attempts (id, turn_id, attempt, status, phase, checkpoint_json, started_at, updated_at)
VALUES (?, ?, 1, 'running', 'preparing', '{}', ?, ?)`,
		attemptID, turnID, at, at)
	testutil.FailErr(t, "insert turn attempt", err)
	_, err = database.ExecContext(t.Context(), `
INSERT INTO model_outputs (id, turn_attempt_id, session_id, project_id, iteration, message_id, provider_id, model, content_blob_sha256, finish_reason, created_at, settled_at, scripted)
VALUES (?, ?, ?, ?, 1, 'msg-1', 'prov', 'model', ?, 'stop', ?, ?, 0)`,
		"out-"+sessionID, attemptID, sessionID, projectID, sha, at, at)
	testutil.FailErr(t, "insert model output", err)
}

func seedBriefingManifestCiting(t *testing.T, database Handle, projectID, sha string) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `
INSERT INTO briefing_manifests (project_id, manifest_hash, profile_id, profile_version, section_id, template_id, template_version, content_blob_sha256, coverage_json, unavailable_inputs, created_at)
VALUES (?, ?, 'prof', '1', 'sec', 'tpl', '1', ?, '{}', 0, '2026-08-26T00:00:00Z')`,
		projectID, sha, sha)
	testutil.FailErr(t, "insert briefing manifest", err)
}

func contentBlobObjectCount(t *testing.T, database Handle, projectID, sha string) int {
	t.Helper()
	var n int
	err := database.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM content_blob_objects WHERE project_id = ? AND sha256 = ?`,
		projectID, sha).Scan(&n)
	testutil.FailErr(t, "count content blob objects", err)
	return n
}

// Each reference class (evidence_records, model_outputs, briefing_manifests)
// independently marks a queued blob as referenced and blocks deletion within
// its own project while never retaining another project's copy of the digest.
func TestContentBlobGCGuardProtectsEachReferenceClassPerProject(t *testing.T) {
	const otherProject = "11111111-2222-4333-8444-555555555555"
	seeders := []struct {
		name string
		seed func(t *testing.T, database Handle, sessionID, projectID, sha string)
	}{
		{name: "evidence_records", seed: seedEvidenceRecordCiting},
		{name: "model_outputs", seed: seedModelOutputCiting},
		{name: "briefing_manifests", seed: func(t *testing.T, database Handle, _ string, projectID, sha string) {
			seedBriefingManifestCiting(t, database, projectID, sha)
		}},
	}
	for _, tc := range seeders {
		t.Run(tc.name, func(t *testing.T) {
			database := openTestDB(t)
			queries := New(database)
			testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
			testdbseed.InsertProject(t, database, otherProject)
			testdbseed.InsertSession(t, database, "sess-own", testdbseed.DefaultProjectID)
			testdbseed.InsertSession(t, database, "sess-other", otherProject)

			seedContentBlobObject(t, database, testdbseed.DefaultProjectID, gcGuardSha)
			seedContentBlobObject(t, database, otherProject, gcGuardSha)
			testutil.FailErr(t, "queue own candidate", queries.QueueContentBlobReclaim(t.Context(), QueueContentBlobReclaimParams{
				ProjectID: testdbseed.DefaultProjectID, Sha256: gcGuardSha,
			}))
			testutil.FailErr(t, "queue other candidate", queries.QueueContentBlobReclaim(t.Context(), QueueContentBlobReclaimParams{
				ProjectID: otherProject, Sha256: gcGuardSha,
			}))

			// Seed a sole reference in DefaultProjectID only.
			tc.seed(t, database, "sess-own", testdbseed.DefaultProjectID, gcGuardSha)

			candidates, err := queries.ListContentBlobReclaimCandidates(t.Context(), 10)
			testutil.FailErr(t, "ListContentBlobReclaimCandidates", err)
			referencedByProject := map[string]int64{}
			for _, c := range candidates {
				if c.Sha256 == gcGuardSha {
					referencedByProject[c.ProjectID] = c.Referenced
				}
			}
			if referencedByProject[testdbseed.DefaultProjectID] != 1 {
				t.Fatalf("%s: own project referenced = %d, want 1", tc.name, referencedByProject[testdbseed.DefaultProjectID])
			}
			if referencedByProject[otherProject] != 0 {
				t.Fatalf("%s: other project referenced = %d, want 0", tc.name, referencedByProject[otherProject])
			}

			deletedOwn, err := queries.DeleteUnreferencedContentBlobObject(t.Context(), DeleteUnreferencedContentBlobObjectParams{
				ProjectID: testdbseed.DefaultProjectID, Sha256: gcGuardSha,
			})
			testutil.FailErr(t, "delete own referenced blob", err)
			if deletedOwn != 0 {
				t.Fatalf("%s: deleted own referenced blob = %d, want 0", tc.name, deletedOwn)
			}
			if got := contentBlobObjectCount(t, database, testdbseed.DefaultProjectID, gcGuardSha); got != 1 {
				t.Fatalf("%s: own object rows = %d, want 1", tc.name, got)
			}

			deletedOther, err := queries.DeleteUnreferencedContentBlobObject(t.Context(), DeleteUnreferencedContentBlobObjectParams{
				ProjectID: otherProject, Sha256: gcGuardSha,
			})
			testutil.FailErr(t, "delete other unreferenced blob", err)
			if deletedOther != 1 {
				t.Fatalf("%s: deleted other project blob = %d, want 1", tc.name, deletedOther)
			}
			if got := contentBlobObjectCount(t, database, otherProject, gcGuardSha); got != 0 {
				t.Fatalf("%s: other object rows = %d, want 0", tc.name, got)
			}
		})
	}
}

// A row re-referenced after the batch listing must survive the delete; the
// statement re-checks reachability itself.
func TestDeleteUnreferencedContentBlobObjectKeepsReReferencedBody(t *testing.T) {
	database := openTestDB(t)
	queries := New(database)
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "sess-1", testdbseed.DefaultProjectID)
	seedContentBlobObject(t, database, testdbseed.DefaultProjectID, gcGuardSha)
	// The re-reference that landed after the candidate was listed.
	seedEvidenceRecordCiting(t, database, "sess-1", testdbseed.DefaultProjectID, gcGuardSha)

	deleted, err := queries.DeleteUnreferencedContentBlobObject(t.Context(), DeleteUnreferencedContentBlobObjectParams{
		ProjectID: testdbseed.DefaultProjectID, Sha256: gcGuardSha,
	})
	testutil.FailErr(t, "DeleteUnreferencedContentBlobObject", err)
	if deleted != 0 {
		t.Fatalf("deleted = %d want 0: a re-referenced body must survive the sweep", deleted)
	}
	if got := contentBlobObjectCount(t, database, testdbseed.DefaultProjectID, gcGuardSha); got != 1 {
		t.Fatalf("object rows = %d want 1", got)
	}
}

// A genuinely unreferenced body is still reclaimed.
func TestDeleteUnreferencedContentBlobObjectDeletesUnreferencedBody(t *testing.T) {
	database := openTestDB(t)
	queries := New(database)
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
	seedContentBlobObject(t, database, testdbseed.DefaultProjectID, gcGuardSha)

	deleted, err := queries.DeleteUnreferencedContentBlobObject(t.Context(), DeleteUnreferencedContentBlobObjectParams{
		ProjectID: testdbseed.DefaultProjectID, Sha256: gcGuardSha,
	})
	testutil.FailErr(t, "DeleteUnreferencedContentBlobObject", err)
	if deleted != 1 {
		t.Fatalf("deleted = %d want 1 for an unreferenced body", deleted)
	}
	if got := contentBlobObjectCount(t, database, testdbseed.DefaultProjectID, gcGuardSha); got != 0 {
		t.Fatalf("object rows = %d want 0", got)
	}
}

// Reachability is project-scoped: another project's reference to the same
// digest does not retain this project's body.
func TestDeleteUnreferencedContentBlobObjectIsProjectScoped(t *testing.T) {
	database := openTestDB(t)
	queries := New(database)
	const otherProject = "11111111-2222-4333-8444-555555555555"
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
	testdbseed.InsertProject(t, database, otherProject)
	testdbseed.InsertSession(t, database, "sess-other", otherProject)
	seedContentBlobObject(t, database, testdbseed.DefaultProjectID, gcGuardSha)
	seedEvidenceRecordCiting(t, database, "sess-other", otherProject, gcGuardSha)

	deleted, err := queries.DeleteUnreferencedContentBlobObject(t.Context(), DeleteUnreferencedContentBlobObjectParams{
		ProjectID: testdbseed.DefaultProjectID, Sha256: gcGuardSha,
	})
	testutil.FailErr(t, "DeleteUnreferencedContentBlobObject", err)
	if deleted != 1 {
		t.Fatalf("deleted = %d want 1: another project's reference must not retain this one", deleted)
	}
}
