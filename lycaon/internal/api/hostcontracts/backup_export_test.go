package hostcontracts

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestBackupExportReportsMissingRetainedData(t *testing.T) {
	configDir := t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(configDir, "store.db"))
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	_, err := database.ExecContext(t.Context(), `INSERT INTO artifacts
		(id,project_id,content_hash,mime,source,created_at,updated_at)
		VALUES ('missing',?,?,'image/png','user','2026-09-10','2026-09-10')`, testdbseed.DefaultProjectID, strings.Repeat("a", 64))
	testutil.FailErr(t, "seed missing artifact reference", err)
	srv := contractfixture.NewTestServer(t, contractfixture.WithSessionStore(store.NewSQL(database)), func(d *hostapi.Dependencies) {
		d.Storage.DataDir, d.Storage.StorePath = configDir, filepath.Join(configDir, "store.db")
	})
	request := httptest.NewRequest(http.MethodGet, "/v1/backup", nil)
	request.Header.Set("Authorization", "Bearer "+hostapi.TestAPIToken)
	response := httptest.NewRecorder()
	srv.ServeHTTP(response, request)
	contractfixture.AssertErrorResponse(t, response, http.StatusConflict, "backup_incomplete")
	if response.Header().Get("Content-Disposition") != "" {
		t.Fatal("incomplete backup was offered as a download")
	}
}

func TestBackupExportNamesWhatItNeeds(t *testing.T) {
	const branch = "0123456789abcdef/job"
	address := enginepaths.WorkerBranchesDirName + "/" + branch
	volume := filepath.Join(t.TempDir(), "absent")
	for reason, needs := range map[string]struct {
		field, name string
		layout      workspace.JobMetaPreparation
		placed      bool
	}{
		"volume_unavailable": {field: "volume", name: volume, placed: true},
		"worker_unsaved": {field: "worker", name: "implementer", layout: workspace.JobMetaPreparation{
			AdapterID: adapter.AdapterFUSELinux, PreparationKind: adapter.PreparationMounted, VisibilityMode: adapter.VisibilityLive,
		}},
	} {
		t.Run(reason, func(t *testing.T) {
			configDir := t.TempDir()
			database := testdbfixture.OpenPath(t, filepath.Join(configDir, "store.db"))
			projectDir := t.TempDir()
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, projectDir)
			_, err := database.ExecContext(t.Context(), `INSERT INTO worker_jobs(id,project_id,agent_type,prompt,brief,workspace_relpath,created_at)
				VALUES('job',?,'implementer','work','work',?,'2026-01-01T00:00:00Z')`, testdbseed.DefaultProjectID, address)
			testutil.FailErr(t, "insert worker", err)
			testutil.FailErr(t, "write layout", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Join(configDir, address)), workspace.JobMeta{
				Roots:              []workspace.JobMetaRoot{{ID: "primary", Label: "primary", Path: projectDir, IsPrimary: true}},
				JobMetaPreparation: needs.layout,
			}))
			if needs.placed {
				registry, err := json.Marshal(workerplacement.Registry{
					FormatVersion: 1, Branches: map[string]string{branch: "folder"},
					Folders: []workerplacement.Folder{{ID: "folder", Path: filepath.Join(volume, "workers"), VolumeRoot: volume, Kind: workerplacement.KindVolumeRoot}},
				})
				testutil.FailErr(t, "encode registry", err)
				testutil.FailErr(t, "write registry", os.WriteFile(filepath.Join(configDir, enginepaths.WorkerPlacementsFileName), registry, 0o600))
			}
			srv := contractfixture.NewTestServer(t, contractfixture.WithSessionStore(store.NewSQL(database)), func(d *hostapi.Dependencies) {
				d.Storage.DataDir, d.Storage.StorePath = configDir, filepath.Join(configDir, "store.db")
			})
			request := httptest.NewRequest(http.MethodGet, "/v1/backup", nil)
			request.Header.Set("Authorization", "Bearer "+hostapi.TestAPIToken)
			response := httptest.NewRecorder()
			srv.ServeHTTP(response, request)
			contractfixture.AssertErrorResponse(t, response, http.StatusConflict, "backup_incomplete")
			var body wire.ErrorResponse
			testutil.FailErr(t, "decode response", json.Unmarshal(response.Body.Bytes(), &body))
			if body.Details["reason"] != reason || body.Details[needs.field] != needs.name || !strings.Contains(body.Message, needs.name) {
				t.Fatalf("the refusal does not name the %s: %+v", needs.field, body)
			}
		})
	}
}
