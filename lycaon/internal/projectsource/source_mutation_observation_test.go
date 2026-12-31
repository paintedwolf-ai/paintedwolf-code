package projectsource

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

func pendingObservationWrite(t *testing.T, status SourceMutationStatus) (*SourceMutationService, *Project, *sourceMutationRow) {
	t.Helper()
	service, p, root, _ := sourceMutationFixture(t)
	for _, name := range []string{"a.txt", "unrelated.txt"} {
		testutil.FailErr(t, "seed tracked file", os.WriteFile(filepath.Join(root, name), []byte("before"), 0o600))
		testutil.FailErr(t, "record tracked file", service.settlement.recorder.(*sourceledger.Store).Record(t.Context(), sourceledger.RecordInput{
			RecordLocation: sourceledger.RecordLocation{RootID: p.Roots[0].ID, Path: name}, ProjectID: p.ID, Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser, OperationID: uuid.NewString(), After: []byte("before")}))
	}
	write, err := planProjectSourceWrite(p, SourceWriteRequest{RootID: p.Roots[0].ID, Path: "a.txt", Content: "in app", Encoding: textfile.UTF8, BaseSHA256: textfile.SHA256([]byte("before"))})
	testutil.FailErr(t, "plan pending write", err)
	now := time.Now().UTC()
	row := &sourceMutationRow{memory: testSourceOperationMemory(t), ID: uuid.NewString(), ProjectID: p.ID, Kind: "write", InputDigest: "input", Status: status, CreatedAt: now, UpdatedAt: now,
		Plan: sourceMutationPlan{
			sourceMutationContent:     sourceMutationContent{Before: write.Result.Before, After: write.Result.After, BaseSHA256: write.BaseSHA256, AfterSHA: write.Result.SHA256},
			sourceMutationAttribution: sourceMutationAttribution{ProjectID: p.ID, WorkspaceID: p.WorkspaceID()},
			Kind:                      "write",
			RootID:                    p.Roots[0].ID,
			RootPath:                  root,
			Path:                      "a.txt",
			AbsPath:                   write.Result.AbsPath,
			Changed:                   true,
			Response:                  json.RawMessage(`{}`),
		}}
	testutil.FailErr(t, "persist pending write", service.Journal.insert(t.Context(), row))
	testutil.FailErr(t, "publish before attribution", applyProjectSourceWrite(t.Context(), write))
	return service, p, row
}

func observeMutationPaths(t *testing.T, service *SourceMutationService, p *Project, paths ...string) int {
	t.Helper()
	refs := make([]sourceledger.PathRef, 0, len(paths))
	for _, path := range paths {
		refs = append(refs, sourceledger.PathRef{RootID: p.Roots[0].ID, Path: path})
	}
	count, err := service.settlement.recorder.(*sourceledger.Store).Inventory.ObservePaths(t.Context(), p.ID, []sourceledger.RootSpec{{ID: p.Roots[0].ID, Path: p.Roots[0].Path}}, refs)
	testutil.FailErr(t, "observe tracked paths", err)
	return count
}

func TestPendingMutationDefersOnlyItsAffectedPath(t *testing.T) {
	for _, status := range []SourceMutationStatus{SourceMutationPrepared, SourceMutationFileApplied} {
		t.Run(string(status), func(t *testing.T) {
			service, p, row := pendingObservationWrite(t, status)
			testutil.FailErr(t, "write unrelated outside change", os.WriteFile(filepath.Join(p.Roots[0].Path, "unrelated.txt"), []byte("outside"), 0o600))
			if count := observeMutationPaths(t, service, p, "a.txt", "unrelated.txt"); count != 1 {
				t.Fatalf("pending operation suppressed unrelated change: recorded=%d", count)
			}
			testutil.FailErr(t, "commit pending attribution", service.settlement.commit(t.Context(), row))
			if count := observeMutationPaths(t, service, p, "a.txt", "unrelated.txt"); count != 0 {
				t.Fatalf("committed write received duplicate attribution: %d", count)
			}
			testutil.FailErr(t, "write later outside change", os.WriteFile(filepath.Join(p.Roots[0].Path, "a.txt"), []byte("outside later"), 0o600))
			if count := observeMutationPaths(t, service, p, "a.txt"); count != 1 {
				t.Fatal("resolved mutation suppressed later outside write")
			}
		})
	}
}

type pausedMutationScope struct {
	service  *SourceMutationService
	observed chan struct{}
	resume   chan struct{}
	once     sync.Once
}

func (p *pausedMutationScope) ObservationScope(ctx context.Context, tx *sql.Tx, projectID string) (sourceledger.MutationObservationScope, error) {
	pending, err := p.service.Journal.ObservationScope(ctx, tx, projectID)
	if pending != nil && err == nil {
		p.once.Do(func() {
			close(p.observed)
			select {
			case <-p.resume:
			case <-ctx.Done():
			}
		})
	}
	return pending, err
}

func TestMutationCommitRacingObservationDoesNotCreateOutsideEffect(t *testing.T) {
	service, p, row := pendingObservationWrite(t, SourceMutationFileApplied)
	scope := &pausedMutationScope{service: service, observed: make(chan struct{}), resume: make(chan struct{})}
	service.settlement.recorder.(*sourceledger.Store).SetMutationScopeProvider(scope)
	type result struct {
		count int
		err   error
	}
	finished := make(chan result, 1)
	go func() {
		count, err := service.settlement.recorder.(*sourceledger.Store).Inventory.ObservePaths(t.Context(), p.ID, []sourceledger.RootSpec{{ID: p.Roots[0].ID, Path: p.Roots[0].Path}}, []sourceledger.PathRef{{RootID: p.Roots[0].ID, Path: "a.txt"}})
		finished <- result{count, err}
	}()
	select {
	case <-scope.observed:
	case <-t.Context().Done():
		close(scope.resume)
		t.Fatal("observation did not read pending registry")
	}
	commitFinished := make(chan error, 1)
	commitStarted := make(chan struct{})
	go func() {
		close(commitStarted)
		commitFinished <- service.settlement.commit(t.Context(), row)
	}()
	<-commitStarted
	close(scope.resume)
	testutil.FailErr(t, "commit racing the observation transaction", <-commitFinished)
	observed := <-finished
	testutil.FailErr(t, "finish racing observation", observed.err)
	if observed.count != 0 {
		t.Fatal("racing commit produced outside attribution")
	}
	if count := observeMutationPaths(t, service, p, "a.txt"); count != 0 {
		t.Fatal("retry duplicated committed user write")
	}
}

func TestMutationObservationScopeIncludesRenameAndBatchDescendants(t *testing.T) {
	plan := sourceMutationPlan{Kind: "batch_write", Changed: true, Writes: []sourceMutationPlan{
		{Kind: "rename", RootID: "root", Path: "new", FromPath: "old", Changed: true},
		{Kind: "write", RootID: "root", Path: "other/file", Changed: true},
	}}
	for _, path := range []string{"old/file", "new/file", "other/file"} {
		if !pendingMutationObservations(plan.observationPaths()).Pending(sourcebranch.Trunk, "root", path) {
			t.Fatalf("pending mutation did not cover %s", path)
		}
	}
	for _, path := range []string{"oldish/file", "unrelated"} {
		if pendingMutationObservations(plan.observationPaths()).Pending(sourcebranch.Trunk, "root", path) {
			t.Fatalf("pending mutation covered unrelated %s", path)
		}
	}
	if pendingMutationObservations(plan.observationPaths()).Pending(sourcebranch.ForWorktree("other"), "root", "new/file") || pendingMutationObservations(plan.observationPaths()).Pending(sourcebranch.Trunk, "other-root", "new/file") {
		t.Fatal("pending mutation crossed branch or root")
	}
}

func TestRecoveryKeepsAdmissionIdentityAndRefusesDivergedBytes(t *testing.T) {
	for _, diverged := range []bool{false, true} {
		t.Run(fmt.Sprintf("diverged=%v", diverged), func(t *testing.T) {
			service, p, row := pendingObservationWrite(t, SourceMutationFileApplied)
			personID := row.Plan.PersonID
			if personID == "" {
				t.Fatal("admission did not capture a person")
			}
			if diverged {
				testutil.FailErr(t, "replace pending bytes", os.WriteFile(row.Plan.AbsPath, []byte("later outside edit"), 0o600))
			}
			restarted := NewSourceMutationService(service.Journal.db, service.settlement.recorder.(*sourceledger.Store))
			ctx := people.WithCaller(t.Context(), people.Person{ID: uuid.NewString(), Role: api.PersonRoleOwner})
			testutil.FailErr(t, "recover with different caller", restarted.Recover(ctx))
			loaded, found, err := restarted.Journal.load(t.Context(), row.ID)
			testutil.FailErr(t, "load recovered receipt", err)
			if !found || loaded.Plan.PersonID != personID {
				t.Fatal("recovery changed admission identity")
			}
			if diverged {
				if loaded.Status != SourceMutationDiverged || loaded.Error == "" {
					t.Fatalf("diverged status=%s", loaded.Status)
				}
				assertSourceHistoryFile(t, p.Roots[0].Path, "a.txt", "later outside edit")
			} else {
				if loaded.Status != SourceMutationCommitted {
					t.Fatalf("settlement status=%s: %s", loaded.Status, loaded.Error)
				}
				var recordedPerson string
				testutil.FailErr(t, "read attribution", service.Journal.db.QueryRowContext(t.Context(), `SELECT person_id FROM source_operations WHERE operation_key = ?`, row.ID).Scan(&recordedPerson))
				if recordedPerson != personID {
					t.Fatalf("attribution person=%s want=%s", recordedPerson, personID)
				}
			}
		})
	}
}

func TestMutationDomainsPreserveDurableFlatPlan(t *testing.T) {
	for _, stored := range []string{
		`{"project_id":"p","workspace_id":"worktree:w","branch_id":"worktree:w","session_id":"s","turn":4,"person_id":"person","batch_id":"batch","cause":"restore","agent":{"job_id":"job","tool_call_id":"call","tool_name":"write","workspace_kind":"worker"},"agent_effect":null,"kind":"write","root_id":"root","root_path":"/root","path":"a","from_path":"old","to_path":"new","abs_path":"/root/a","from_abs":"/root/old","to_abs":"/root/new","cross_volume":true,"hold_abs":"/root/hold","move_cleanup_started":true,"hold_started":true,"destination_identity":"dest","effect_started":true,"stage_identity":"stage","publication_mode":448,"stage_abs":"/root/stage","recovery_id":"recover","recovery_count":2,"delete_identity":"delete","delete_started":true,"disposal":"trash","native_trash":{"receipt":{"format_version":1,"platform":"linux","path":"/trash/a","identity":"delete"},"returning":true},"entry_kind":"file","recursive":true,"encoding":"utf-8","base_sha256":"base","after_sha256":"after","tree_sha256":"tree","entry_identity":"entry","before":"YmVmb3Jl","after":"YWZ0ZXI=","before_size":6,"after_size":5,"changed":true,"file_id":"file","derived_from_version_id":"version","history_entry_id":"history","history_transition":"undo","writes":[{"project_id":"child","workspace_id":"","kind":"write","root_id":"root","root_path":"/root","after":"Y2hpbGQ=","changed":true,"response":{}}],"response":{}}`,
		`{"project_id":"p","workspace_id":"worktree:w","branch_id":"worktree:w","session_id":"session","turn":4,"person_id":"person","batch_id":"batch","cause":"restore","agent":{"job_id":"job","tool_call_id":"call","tool_name":"write","workspace_kind":"worker"},"kind":"write","root_id":"root","root_path":"/root","changed":true,"response":{}}`,
		`{"project_id":"","workspace_id":"","kind":"","root_id":"","root_path":"","changed":false,"response":null}`,
	} {
		var plan sourceMutationPlan
		testutil.FailErr(t, "decode durable plan", json.Unmarshal([]byte(stored), &plan))
		encoded, err := json.Marshal(plan)
		testutil.FailErr(t, "encode durable plan", err)
		var before, after map[string]any
		testutil.FailErr(t, "decode stored keys", json.Unmarshal([]byte(stored), &before))
		testutil.FailErr(t, "decode emitted keys", json.Unmarshal(encoded, &after))
		if before["agent_effect"] == nil {
			delete(before, "agent_effect")
		}
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("durable plan keys changed: %s", encoded)
		}
	}
}

func TestMutationPlanKeepsEmptyBytesAndUnknownFieldSemantics(t *testing.T) {
	const stored = `{"project_id":"p","workspace_id":"","kind":"write","root_id":"r","root_path":"/r","changed":false,"response":null,"before":null,"after":"","unrecognized_intent":true}`
	var plan sourceMutationPlan
	testutil.FailErr(t, "decode sparse stored plan", json.Unmarshal([]byte(stored), &plan))
	if plan.Before != nil || len(plan.After) != 0 || plan.EffectStarted {
		t.Fatal("sparse plan changed intent")
	}
	encoded, err := json.Marshal(plan)
	testutil.FailErr(t, "encode sparse plan", err)
	var fields map[string]json.RawMessage
	testutil.FailErr(t, "read emitted fields", json.Unmarshal(encoded, &fields))
	for _, omitted := range []string{"before", "after", "unrecognized_intent"} {
		if _, exists := fields[omitted]; exists {
			t.Fatalf("unexpected emitted key %s", omitted)
		}
	}
}

func TestRecoveryNeedsReadableSettlement(t *testing.T) {
	for _, damage := range []string{"missing", "unreadable"} {
		t.Run(damage, func(t *testing.T) {
			s, p, row := pendingObservationWrite(t, SourceMutationFileApplied)
			testutil.FailErr(t, "change pending file", os.WriteFile(row.Plan.AbsPath, []byte("outside"), 0o600))
			statement := "DELETE FROM source_mutations WHERE id=NEW.id"
			if damage == "unreadable" {
				statement = "UPDATE source_mutations SET plan_json='[]' WHERE id=NEW.id"
			}
			_, err := s.Journal.db.ExecContext(t.Context(), "CREATE TRIGGER lose_receipt AFTER UPDATE OF status ON source_mutations WHEN NEW.status='diverged' BEGIN "+statement+"; END")
			testutil.FailErr(t, "interrupt settlement read", err)
			err = s.Recover(t.Context())
			if !errors.Is(err, ErrSourceMutationDiverged) {
				t.Fatalf("lost original failure: %v", err)
			}
			if damage == "unreadable" {
				var decode *json.UnmarshalTypeError
				if !errors.As(err, &decode) {
					t.Fatalf("lost receipt read failure: %v", err)
				}
			}
			assertSourceHistoryFile(t, p.Roots[0].Path, "a.txt", "outside")
		})
	}
}
