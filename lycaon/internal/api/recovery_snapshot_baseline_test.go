package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/go-chi/chi/v5"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testbackup"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func writeRefusedStoreAndSnapshot(t *testing.T) (configDir, dbPath, snapshotPath string) {
	t.Helper()
	configDir = t.TempDir()
	dbPath = filepath.Join(configDir, "store.db")

	ctx := context.Background()
	store, err := db.Open(dbPath)
	testutil.FailErr(t, "open source store", err)
	snapshotPath = testbackup.Recovery(t, store, dbPath)
	testutil.FailErr(t, "close source store", store.Shutdown(ctx))

	testutil.FailErr(t, "write refused store", os.WriteFile(dbPath, []byte("refused"), 0o600))
	return configDir, dbPath, snapshotPath
}

func TestRecoveryStateHidesACorruptSnapshot(t *testing.T) {
	ctx := context.Background()
	_, dbPath, snapshotPath := writeRefusedStoreAndSnapshot(t)

	if available, _ := probeRecoverySnapshot(ctx, dbPath); !available {
		t.Fatal("a baseline snapshot must be offered")
	}

	testutil.FailErr(t, "corrupt recovery manifest", os.WriteFile(filepath.Join(snapshotPath, "manifest.json"), []byte("corrupt"), 0o600))
	if available, at := probeRecoverySnapshot(ctx, dbPath); available {
		t.Fatalf("a corrupt recovery archive was still advertised (at=%q)", at)
	}
}

func TestRestoreRecoverySnapshotRefusesACorruptSnapshot(t *testing.T) {
	configDir, dbPath, snapshotPath := writeRefusedStoreAndSnapshot(t)
	testutil.FailErr(t, "corrupt recovery manifest", os.WriteFile(filepath.Join(snapshotPath, "manifest.json"), []byte("corrupt"), 0o600))

	srv := NewRecoveryServer(context.Background(), RecoveryServerOpts{
		APIToken: TestAPIToken,
		DBPath:   dbPath,
		DataDir:  configDir,
		Incompatible: &db.StoreIncompatibleError{
			Reason: db.RecoveryReasonIntegrityFailed,
			Detail: "integrity check failed",
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/backup/restore/recovery-snapshot", nil)
	req.Header.Set("Authorization", "Bearer "+TestAPIToken)
	response := httptest.NewRecorder()
	srv.ServeHTTP(response, req)

	if response.Code != http.StatusConflict {
		t.Fatalf("restore status=%d body=%s, want a refusal instead of a restore that the next boot rejects",
			response.Code, response.Body.String())
	}
	if _, err := os.Stat(filepath.Join(configDir, "restore.pending.json")); !os.IsNotExist(err) {
		t.Fatal("a corrupt recovery snapshot published a pending marker")
	}
}

// A restore that fails for the app's own reasons must not blame the file the
// person chose, before or after the store opens.
func TestRestoreNamesWhatStoppedIt(t *testing.T) {
	const archive = "/v1/backup/restore"
	for _, tc := range []struct {
		name   string
		path   string
		body   io.Reader
		before func(t *testing.T, dataDir string)
		want   wire.ApiErrorCode
	}{
		{"data folder takes no file", archive, strings.NewReader("archive"), func(t *testing.T, dataDir string) {
			testutil.FailErr(t, "remove data folder", os.RemoveAll(dataDir))
		}, wire.ApiErrorCodeBackupStorageFailed},
		{"upload breaks off", archive, io.MultiReader(strings.NewReader("arch"), iotest.ErrReader(io.ErrUnexpectedEOF)), nil, wire.ApiErrorCodeBackupUploadIncomplete},
		{"file is no backup", archive, strings.NewReader("archive"), nil, wire.ApiErrorCodeBackupInvalid},
		{"no recovery snapshot", archive + "/recovery-snapshot", nil, nil, wire.ApiErrorCodeRecoverySnapshotNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			dbPath := filepath.Join(dataDir, "store.db")
			testutil.FailErr(t, "write refused store", os.WriteFile(dbPath, []byte("refused"), 0o600))
			srv := NewRecoveryServer(t.Context(), RecoveryServerOpts{APIToken: TestAPIToken, DBPath: dbPath, DataDir: dataDir})
			if tc.before != nil {
				tc.before(t, dataDir)
			}
			request := newAuthedRequest(http.MethodPost, tc.path, tc.body)
			request.Header.Set("Content-Type", "application/zip")
			response := httptest.NewRecorder()
			srv.ServeHTTP(response, request)
			var refused wire.ErrorResponse
			testutil.FailErr(t, "decode refusal", json.Unmarshal(response.Body.Bytes(), &refused))
			if refused.Code != tc.want || response.Code != tc.want.HTTPStatus() || refused.Title == "" || refused.SuggestedAction == "" {
				t.Fatalf("restore = %d %+v, want %s with its notice", response.Code, refused, tc.want)
			}
		})
	}
}

// The detail is the diagnostic line under Den's own copy, so replacing it with
// that copy deletes the only statement of what actually happened.
func TestRecoveryStateKeepsTheDiagnosticDetail(t *testing.T) {
	_, dbPath, _ := writeRefusedStoreAndSnapshot(t)
	state := buildRecoveryState(context.Background(), dbPath, &db.StoreIncompatibleError{
		Reason: db.RecoveryReasonIntegrityFailed,
		Detail: "a staged restore could not be applied: install store.db: read-only file system",
	})
	if state.Detail != "a staged restore could not be applied: install store.db: read-only file system" {
		t.Fatalf("recovery detail = %q, want the cause the boot reported", state.Detail)
	}
}

func TestQuarantinedStoreExposesRecoveryAndRefusesRoutes(t *testing.T) {
	store := testdbfixture.Open(t, "store.db")
	_, err := store.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF`)
	testutil.FailErr(t, "disable fixture foreign keys", err)
	_, err = store.ExecContext(t.Context(), `INSERT INTO project_roots(id,project_id,path,label,added_at) VALUES('invalid','absent','/absent','absent','2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "inject damaged relation", err)
	if err := db.AuditIntegrity(t.Context(), store); !errors.Is(err, db.ErrStoreIncompatible) {
		t.Fatalf("audit = %v", err)
	}
	server := &Server{Routes: routeHandlers{Storage: &Storage{database: store}}, router: chi.NewRouter(), responses: httpio.Responder{Notices: testUserNotices(t)}}
	server.router.Get("/health", server.handleHealth)
	reached := false
	server.router.Post("/v1/backup/restore", func(http.ResponseWriter, *http.Request) { reached = true })
	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/backup/restore", nil))
	if reached {
		t.Fatal("quarantined host admitted a route before shutdown")
	}
	assertErrorResponse(t, response, http.StatusServiceUnavailable, string(wire.ApiErrorCodeHistoryIntegrityFailed))
	health := server.healthPayload()
	if health.Status != "recovery" || health.RecoveryReason != "integrity_failed" {
		t.Fatalf("health = %+v", health)
	}
	response = httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("health status = %d", response.Code)
	}
}

func TestRecoveryHealthReportsTheSpaceAnUpgradeNeeds(t *testing.T) {
	_, dbPath, _ := writeRefusedStoreAndSnapshot(t)
	space := &db.InsufficientSpaceError{NeededBytes: 3 << 30, AvailableBytes: 1 << 30}
	state := buildRecoveryState(context.Background(), dbPath, &db.StoreIncompatibleError{
		Reason: db.RecoveryReasonInsufficientSpace, Detail: space.Error(), Space: space,
	})
	var resp healthResponse
	resp.setRecovery(state)
	if resp.RecoveryReason != "insufficient_space" || resp.RecoverySpaceNeeded != 3<<30 || resp.RecoverySpaceAvailable != 1<<30 {
		t.Fatalf("recovery health = %+v, want the reason and both sizes", resp)
	}
}
