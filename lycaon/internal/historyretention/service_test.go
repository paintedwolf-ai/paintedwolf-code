package historyretention

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/upgradefixture"
	"github.com/lycaon/lycaon/internal/workcount/workcounttest"
	"github.com/lycaon/lycaon/pkg/api"
)

func newTestService(t *testing.T) *Service {
	t.Helper()
	root := t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(root, "store.db"))
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	s := New(database, filepath.Join(root, "store.db"), nil)
	s.Now = func() time.Time { return time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(s.closePlans)
	return s
}

func seedReceipts(t *testing.T, s *Service, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		_, err := s.Database.ExecContext(t.Context(), `INSERT INTO llm_calls(id,project_id,session_id,status,started_at,completed_at,prompt_tokens,estimated_nano_usd) VALUES(?,?,?,'reported',?,?,7,100)`, fmt.Sprintf("receipt-%04d", i), testdbseed.DefaultProjectID, "session", "2020-01-01T00:00:00Z", "2020-01-01T00:00:00Z")
		testutil.FailErr(t, "seed receipt", err)
	}
}

func agedReceiptRequest() api.HistoryRetentionRequest {
	p := DefaultPolicy()
	p.ReceiptDetail = api.HistoryRetentionRule{Mode: "max_age", MaxAgeDays: 30}
	return api.HistoryRetentionRequest{Policy: p}
}

func TestDefaultPolicyRetainsAllHistoricalClasses(t *testing.T) {
	s := newTestService(t)
	seedReceipts(t, s, 1)
	p, err := s.Preview(t.Context(), api.HistoryRetentionRequest{Policy: DefaultPolicy()}, "")
	testutil.FailErr(t, "preview indefinite policy", err)
	if p.EligibleCount != 0 {
		t.Fatalf("indefinite policy selected %d owners", p.EligibleCount)
	}
	for _, rule := range classRules {
		_, err := listCandidates(t.Context(), s.Database, rule.class, "", "2026-09-11T12:00:00Z", "", "")
		testutil.FailErr(t, "query "+rule.class, err)
	}
	testutil.FailErr(t, "measure storage", s.refreshUsage(t.Context()))
}

func TestDefaultPolicyKeepsExactHistoricalBodiesAcrossDecades(t *testing.T) {
	s := newTestService(t)
	projectDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, s.Database, testdbseed.DefaultProjectID, projectDir)
	evidence, err := upgradefixture.SeedSourceHistory(t.Context(), s.Database, s.DataDir, projectDir, testdbseed.DefaultProjectID, "session")
	testutil.FailErr(t, "seed durable historical bodies", err)
	seedReceipts(t, s, 1)
	for _, year := range []int{2050, 2100} {
		s.Now = func() time.Time { return time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC) }
		request := api.HistoryRetentionRequest{Policy: DefaultPolicy()}
		preview, err := s.Preview(t.Context(), request, "")
		testutil.FailErr(t, "evaluate decades of default retention", err)
		request.PreviewToken = preview.Token
		result, err := s.Prune(t.Context(), request, "")
		testutil.FailErr(t, "execute default no-loss selection", err)
		if preview.EligibleCount != 0 || result.RemovedCount != 0 {
			t.Fatalf("default policy removed history in %d: %+v", year, result)
		}
		testutil.FailErr(t, "reconstruct exact retained history decades later", upgradefixture.VerifySourceHistory(t.Context(), s.Database, s.DataDir, testdbseed.DefaultProjectID, "session", evidence))
		var receipts int
		testutil.FailErr(t, "count retained individual receipts", s.Database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM llm_calls`).Scan(&receipts))
		if receipts != 1 {
			t.Fatalf("default policy lost individual receipt detail in %d", year)
		}
	}
}

func TestRecoverySnapshotsReportLogicalBytesWithoutPhysicalAllocationClaim(t *testing.T) {
	s := newTestService(t)
	dir := filepath.Join(s.DataDir, "upgrade-recovery", "point", "projects", "project")
	testutil.FailErr(t, "create nested recovery fixture", os.MkdirAll(dir, 0o700))
	testutil.FailErr(t, "seed retained recovery body", os.WriteFile(filepath.Join(dir, "body"), []byte("retained"), 0o600))
	testutil.FailErr(t, "measure recovery storage", s.refreshUsage(t.Context()))
	for _, lane := range s.lanes {
		if lane.ID == "upgrade-recovery" {
			if lane.LogicalBytes != 8 || lane.StoredBytes != 0 {
				t.Fatalf("recovery allocation was overstated: %+v", lane)
			}
			return
		}
	}
	t.Fatal("recovery storage lane missing")
}

func TestAttachmentUsageMeasuresCompressedFiles(t *testing.T) {
	s := newTestService(t)
	attachments := blobstore.Store{Root: project.HostDataDir(s.DataDir, testdbseed.DefaultProjectID), Dir: tooloutput.AttachmentSpillDir}
	body := strings.Repeat("repeated attachment content ", 4096)
	blob, err := attachments.Put("notes.txt", strings.NewReader(body), bytebound.Materialization(int64(len(body))))
	testutil.FailErr(t, "store compressed attachment", err)
	_, err = s.Database.ExecContext(t.Context(), `INSERT INTO prompt_attachment_blobs(project_id,blob_id,byte_size,created_at) VALUES(?,?,?,'2026-09-11T00:00:00Z')`, testdbseed.DefaultProjectID, blob.ID, len(body))
	testutil.FailErr(t, "retain attachment metadata", err)
	testutil.FailErr(t, "measure attachment storage", s.refreshUsage(t.Context()))
	for _, lane := range s.lanes {
		if lane.ID == "attachments" {
			if lane.LogicalBytes != int64(len(body)) || lane.StoredBytes <= 0 || lane.StoredBytes >= lane.LogicalBytes {
				t.Fatalf("attachment compression was not measured: %+v", lane)
			}
			return
		}
	}
	t.Fatal("attachment storage lane missing")
}

func TestReviewedReceiptPruningContinuesOnlyOriginalOwners(t *testing.T) {
	readTombstones := func(t *testing.T, s *Service) map[string]struct{} {
		t.Helper()
		rows, err := s.Database.QueryContext(t.Context(), `SELECT owner_id FROM history_pruned_bodies WHERE class='receipt_detail'`)
		testutil.FailErr(t, "query receipt tombstones", err)
		defer func() { _ = rows.Close() }()
		out := map[string]struct{}{}
		for rows.Next() {
			var ownerID string
			testutil.FailErr(t, "scan tombstone owner_id", rows.Scan(&ownerID))
			out[ownerID] = struct{}{}
		}
		testutil.FailErr(t, "iterate tombstones", rows.Err())
		return out
	}

	s := newTestService(t)
	seedReceipts(t, s, 300)
	original := make(map[string]struct{}, 300)
	for i := 0; i < 300; i++ {
		original[fmt.Sprintf("receipt-%04d", i)] = struct{}{}
	}
	request := agedReceiptRequest()
	preview, err := s.Preview(t.Context(), request, "")
	testutil.FailErr(t, "preview receipt policy", err)
	if preview.EligibleCount != 300 || len(preview.Candidates) != previewBatch || preview.Complete {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	request.PreviewToken = preview.Token
	var removed int64
	seen := map[string]struct{}{}
	batches := 0
	for {
		result, err := s.Prune(t.Context(), request, "")
		testutil.FailErr(t, "prune reviewed receipts", err)
		batches++
		removed += result.RemovedCount
		current := readTombstones(t, s)
		if int64(len(current)) != removed {
			t.Fatalf("batch %d tombstones = %d, want cumulative removed %d", batches, len(current), removed)
		}
		added := 0
		for id := range current {
			if _, ok := original[id]; !ok {
				t.Fatalf("batch %d pruned unreviewed owner %q", batches, id)
			}
			if _, already := seen[id]; !already {
				seen[id] = struct{}{}
				added++
			}
		}
		if int64(added) != result.RemovedCount {
			t.Fatalf("batch %d added %d new tombstones, want %d", batches, added, result.RemovedCount)
		}
		if result.Complete {
			break
		}
		request.PreviewToken = result.PreviewToken
	}
	if removed != 300 || len(seen) != 300 || batches < 2 {
		t.Fatalf("removed=%d unique=%d batches=%d, want 300 across multiple batches", removed, len(seen), batches)
	}
	var tokens, cost int64
	testutil.FailErr(t, "read retained spend", s.Database.QueryRowContext(t.Context(), `SELECT SUM(prompt_tokens),SUM(estimated_nano_usd) FROM llm_call_rollups`).Scan(&tokens, &cost))
	if tokens != 2100 || cost != 30000 {
		t.Fatalf("lost receipt totals: tokens=%d cost=%d", tokens, cost)
	}

	// Inserting a new eligible receipt after a continuation token is issued
	// must reject the continuation with ErrPreviewChanged and remove nothing more.
	drifted := newTestService(t)
	seedReceipts(t, drifted, 300)
	driftReq := agedReceiptRequest()
	driftPreview, err := drifted.Preview(t.Context(), driftReq, "")
	testutil.FailErr(t, "preview drifted receipt policy", err)
	driftReq.PreviewToken = driftPreview.Token
	firstBatch, err := drifted.Prune(t.Context(), driftReq, "")
	testutil.FailErr(t, "prune first batch", err)
	if firstBatch.Complete || firstBatch.PreviewToken == "" || firstBatch.RemovedCount != previewBatch {
		t.Fatalf("unexpected first batch: %+v", firstBatch)
	}
	afterFirst := readTombstones(t, drifted)
	const lateReceiptID = "receipt-late-after-continuation"
	_, err = drifted.Database.ExecContext(t.Context(),
		`INSERT INTO llm_calls(id,project_id,session_id,status,started_at,completed_at,prompt_tokens,estimated_nano_usd) VALUES(?,?,?,'reported',?,?,7,100)`,
		lateReceiptID, testdbseed.DefaultProjectID, "session", "2020-01-01T00:00:00Z", "2020-01-01T00:00:00Z")
	testutil.FailErr(t, "insert late receipt after continuation", err)
	driftReq.PreviewToken = firstBatch.PreviewToken
	if _, err := drifted.Prune(t.Context(), driftReq, ""); !errors.Is(err, ErrPreviewChanged) {
		t.Fatalf("continuation after new receipt error = %v, want ErrPreviewChanged", err)
	}
	afterRefusal := readTombstones(t, drifted)
	if len(afterRefusal) != len(afterFirst) {
		t.Fatalf("refused continuation wrote extra tombstones: before=%d after=%d", len(afterFirst), len(afterRefusal))
	}
	if _, prunedLate := afterRefusal[lateReceiptID]; prunedLate {
		t.Fatalf("late unreviewed receipt %q was pruned", lateReceiptID)
	}
}

func TestProtectionInvalidatesReviewAndExcludesOwner(t *testing.T) {
	s := newTestService(t)
	seedReceipts(t, s, 1)
	request := agedReceiptRequest()
	preview, err := s.Preview(t.Context(), request, "")
	testutil.FailErr(t, "preview", err)
	request.PreviewToken = preview.Token
	testutil.FailErr(t, "protect session", s.Protect(t.Context(), api.HistoryProtection{ScopeType: "session", ScopeID: "session", Protected: true}))
	if _, err := s.Prune(t.Context(), request, ""); !errors.Is(err, ErrPreviewChanged) {
		t.Fatalf("prune protected history: %v", err)
	}
	preview, err = s.Preview(t.Context(), request, "")
	testutil.FailErr(t, "preview protected history", err)
	if preview.EligibleCount != 0 {
		t.Fatalf("protected owner selected: %+v", preview)
	}
}

func TestRestoredPolicyNeedsNewReview(t *testing.T) {
	s := newTestService(t)
	request := agedReceiptRequest()
	preview, err := s.Preview(t.Context(), request, "")
	testutil.FailErr(t, "preview", err)
	request.PreviewToken = preview.Token
	saved, err := s.SetPolicy(t.Context(), request)
	testutil.FailErr(t, "save reviewed policy", err)
	testutil.FailErr(t, "suspend restored policy", SuspendRestoredPolicy(s.DataDir))
	restored, err := readPolicy(s.DataDir)
	testutil.FailErr(t, "read restored policy", err)
	if !restored.Suspended || restored.Revision <= saved.Revision {
		t.Fatalf("restored policy remained enabled: %+v", restored)
	}
}

func TestActiveProjectIsExcludedWithoutHydratingHistory(t *testing.T) {
	s := newTestService(t)
	seedReceipts(t, s, 1)
	_, err := s.Database.ExecContext(t.Context(), `UPDATE sessions SET status='busy' WHERE id='session'`)
	testutil.FailErr(t, "mark busy", err)
	p, err := s.Preview(t.Context(), agedReceiptRequest(), "")
	testutil.FailErr(t, "preview busy project", err)
	if p.EligibleCount != 0 {
		t.Fatalf("busy project selected: %+v", p)
	}
}

func TestSetPolicyRefusesSingleProjectPreview(t *testing.T) {
	s := newTestService(t)
	seedReceipts(t, s, 1)
	request := agedReceiptRequest()
	scoped, err := s.Preview(t.Context(), request, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "preview single project", err)
	request.PreviewToken = scoped.Token
	policyFile := filepath.Join(s.DataDir, PolicyFilename)
	beforeBytes, beforeErr := os.ReadFile(policyFile)
	if _, err := s.SetPolicy(t.Context(), request); !errors.Is(err, ErrPreviewChanged) {
		t.Fatalf("SetPolicy with single-project preview: got %v, want ErrPreviewChanged", err)
	}
	afterBytes, afterErr := os.ReadFile(policyFile)
	if (beforeErr == nil) != (afterErr == nil) || !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("policy file changed after refused SetPolicy: beforeErr=%v afterErr=%v", beforeErr, afterErr)
	}
	full, err := s.Preview(t.Context(), agedReceiptRequest(), "")
	testutil.FailErr(t, "preview all projects", err)
	request.PreviewToken = full.Token
	saved, err := s.SetPolicy(t.Context(), request)
	testutil.FailErr(t, "SetPolicy with full preview", err)
	if saved.Revision != 2 {
		t.Fatalf("saved revision = %d, want 2", saved.Revision)
	}
}

func TestRetentionLoopCountsHourlyWakes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestService(t)
		workcounttest.CheckPeriodic(t, "historyretention.Service.Run", time.Hour, s.Run)
	})
}

func TestPreviewCandidateIDsMatchOpenAPISchema(t *testing.T) {
	s := newTestService(t)
	sha := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	_, err := s.Database.ExecContext(t.Context(), `INSERT INTO source_blob_objects(sha256,size,stored_size,storage_relpath,git_oid_sha1,git_oid_sha256) VALUES(?,100,10,'aa/body.zst','','')`, sha)
	testutil.FailErr(t, "seed checkpoint blob", err)
	_, err = s.Database.ExecContext(t.Context(), `INSERT INTO checkpoint_anchors(session_id,anchor_id,project_id,root_key,sealed_at,manifest_json) VALUES('session','anchor-001',?,'root','2020-01-01T00:00:00Z','{}')`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "seed checkpoint anchor", err)
	_, err = s.Database.ExecContext(t.Context(), `INSERT INTO checkpoint_object_refs(session_id,anchor_id,path,sha256,original_size,mode) VALUES('session','anchor-001','a.go',?,100,420)`, sha)
	testutil.FailErr(t, "seed checkpoint object ref", err)

	policy := DefaultPolicy()
	policy.Checkpoints = api.HistoryRetentionRule{Mode: "max_age", MaxAgeDays: 30}
	preview, err := s.Preview(t.Context(), api.HistoryRetentionRequest{Policy: policy}, "")
	testutil.FailErr(t, "preview checkpoints", err)
	if len(preview.Candidates) == 0 {
		t.Fatal("expected at least one checkpoint candidate in preview")
	}

	raw, err := json.Marshal(preview)
	testutil.FailErr(t, "marshal preview", err)
	var decoded struct {
		Candidates []struct {
			ID string `json:"id"`
		} `json:"candidates"`
	}
	testutil.FailErr(t, "unmarshal preview", json.Unmarshal(raw, &decoded))

	schemaPath := filepath.Join("..", "..", "..", "docs", "openapi", "components", "schemas", "local-data.yaml")
	schemaBytes, err := os.ReadFile(schemaPath)
	testutil.FailErr(t, "read local-data.yaml", err)
	idx := bytes.Index(schemaBytes, []byte("HistoryPruneCandidate:"))
	if idx < 0 {
		t.Fatal("HistoryPruneCandidate schema not found in local-data.yaml")
	}
	patRe := regexp.MustCompile(`pattern:\s*'([^']+)'`)
	match := patRe.FindSubmatch(schemaBytes[idx:])
	if len(match) < 2 {
		t.Fatal("HistoryPruneCandidate.id pattern not found in local-data.yaml")
	}
	idRe := regexp.MustCompile(string(match[1]))
	for _, cand := range decoded.Candidates {
		if !idRe.MatchString(cand.ID) {
			t.Fatalf("serialized candidate id %q does not match OpenAPI schema pattern %q", cand.ID, string(match[1]))
		}
	}
}
