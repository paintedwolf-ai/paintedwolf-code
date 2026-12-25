package app

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// startRecovered builds the app and runs both recovery phases.
func startRecovered(t *testing.T, cfg configuration.Config) (*ServeApp, error) {
	t.Helper()
	app, err := Build(t.Context(), cfg)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = app.Close() })
	report, err := app.recovery.Run(t.Context(), bootrecovery.PhaseServe)
	testutil.FailErr(t, "run the serve phase", err)
	return app, report.Err()
}

// Every registered recovery is held to this, also one that is added later.
func TestTheStartEndsOnlyForWhatEverythingStandsOn(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph for each way to fail")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	damaged := errors.New("damaged")

	var entries, foundations []string
	cfg.TestRecoveryResult = func(entry string, _ error) error {
		entries = append(entries, entry)
		return &bootrecovery.ItemError{Kind: bootrecovery.ItemChat, ID: entry, Err: damaged}
	}
	app, err := startRecovered(t, cfg)
	testutil.FailErr(t, "start with an item left in every recovery", err)
	var named []string
	for _, outcome := range app.recovery.Unsettled() {
		if len(outcome.Items) != 1 || outcome.Items[0].ID != outcome.Name {
			t.Errorf("%s: items = %v, blocked by %v", outcome.Name, outcome.Items, outcome.Blocked)
		}
		named = append(named, outcome.Name)
		if outcome.Foundation {
			foundations = append(foundations, outcome.Name)
		}
	}
	if !slices.Equal(named, entries) {
		t.Errorf("named %v\nwant every recovery that ran: %v", named, entries)
	}
	testutil.FailErr(t, "close", app.Close())
	if len(foundations) == 0 || len(foundations) == len(entries) {
		t.Fatalf("foundations = %v of %d recoveries", foundations, len(entries))
	}

	cfg.TestRecoveryResult = func(entry string, err error) error {
		if slices.Contains(foundations, entry) {
			return err
		}
		return damaged
	}
	app, err = startRecovered(t, cfg)
	testutil.FailErr(t, "start with every part's recovery failed", err)
	if left := len(app.recovery.Unsettled()); left != len(entries)-len(foundations) {
		t.Errorf("%d recoveries named, want %d", left, len(entries)-len(foundations))
	}
	testutil.FailErr(t, "close", app.Close())

	for _, foundation := range foundations {
		cfg.TestRecoveryResult = func(entry string, err error) error {
			if entry == foundation {
				return damaged
			}
			return err
		}
		var unsettled *bootrecovery.UnsettledError
		if _, err := startRecovered(t, cfg); !errors.As(err, &unsettled) {
			t.Errorf("start without %s = %v, want it to end", foundation, err)
		}
	}
}

// One damaged record in every journal that recovery reads leaves the app starting, the other
// records settled and the damaged ones as they were.
func TestDamagedRecordsLeaveTheAppStarting(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph twice")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "build", err)
	t.Cleanup(func() { _ = app.Close() })
	store := app.resources.db
	const project, damagedChat, busyChat = "10000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000002"
	testdbseed.InsertSession(t, store, damagedChat, project)
	testdbseed.InsertSession(t, store, busyChat, project)
	now := timelayout.Format(time.Now().UTC())
	type damage struct {
		kind  bootrecovery.ItemKind
		id    string
		query string
		args  []any
	}
	damages := []damage{
		{bootrecovery.ItemApproval, "damaged-operation", `INSERT INTO approval_operations(checkpoint_id, session_id, option_id, option_json, status, created_at) VALUES ('damaged-operation', ?, 'once', '3', 'prepared', ?)`, []any{damagedChat, now}},
		{bootrecovery.ItemApproval, "damaged-approval", `INSERT INTO checkpoints(id, session_id, project_id, kind, status, created_at) VALUES ('damaged-approval', ?, ?, 'tool_approval', 'pending', 'damaged')`, []any{damagedChat, project}},
		{bootrecovery.ItemChatPermission, "damaged-grant", `INSERT INTO chat_grants(chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, 'damaged-grant', 'gone', '{"kind":"grant","grant":3}', ?)`, []any{damagedChat, now}},
		{bootrecovery.ItemFileChange, "damaged-change", `INSERT INTO source_mutations(id, project_id, kind, input_digest, plan_json, status, created_at, updated_at) VALUES ('damaged-change', ?, 'write', 'x', '3', 'prepared', ?, ?)`, []any{project, now, now}},
		{bootrecovery.ItemFileChange, "damaged-request", `INSERT INTO source_file_requests(id, project_id, person_id, operation, method, uri, body, input_digest, root_scope, state, phase, created_at, updated_at) SELECT 'damaged-request', ?, id, 'copy', 'POST', '/', x'', 'x', '', 'queued', 'queued', 'damaged', ? FROM people WHERE role = 'owner'`, []any{project, now}},
		{bootrecovery.ItemExtension, "damaged-extension", `INSERT INTO extension_operations(id, scope, status, plan_json, created_at) VALUES ('damaged-extension', 'device', 'prepared', '3', ?)`, []any{now}},
		{bootrecovery.ItemWait, "damaged-wait", `INSERT INTO wait_leases(id, session_id, project_id, tool_call_id, profile_id, status, until_complete, conditions_json, created_at, updated_at) VALUES ('damaged-wait', ?, ?, 'call', 'coordinator', 'armed', 0, '3', ?, ?)`, []any{damagedChat, project, now, now}},
		{bootrecovery.ItemWatch, "damaged-watch", `INSERT INTO watch_registrations(watch_id, project_id, owner_kind, session_id, handle, seq, conditions_json, delivery, state, expires_at, created_at, updated_at) VALUES ('damaged-watch', ?, 'session', ?, 'w1', 1, '3', 'collect', 'live', ?, ?, ?)`, []any{project, damagedChat, now, now, now}},
		{bootrecovery.ItemRewind, "damaged-rewind", `INSERT INTO rewind_operations(id, session_id, anchor_message_id, input_digest, project_dir, status, created_at, updated_at) VALUES ('damaged-rewind', ?, 'anchor', 'x', ?, 'applying', ?, ?)`, []any{damagedChat, t.TempDir(), now, now}},
		{bootrecovery.ItemChat, damagedChat, `INSERT INTO turns(id, session_id, project_id, origin, input_json, status, created_at, updated_at, progressed_at) VALUES ('damaged-turn', ?, ?, 'user', '', 'running', 'damaged', ?, ?)`, []any{damagedChat, project, now, now}},
	}
	_, err = store.ExecContext(t.Context(), `INSERT INTO checkpoints(id, session_id, project_id, kind, status, created_at, resolved_at) VALUES ('damaged-operation', ?, ?, 'tool_approval', 'canceled', ?, ?)`, damagedChat, project, now, now)
	testutil.FailErr(t, "insert the checkpoint of the damaged operation", err)
	for _, d := range damages {
		_, err := store.ExecContext(t.Context(), d.query, d.args...)
		testutil.FailErr(t, "insert "+d.id, err)
	}
	const title = "Plan the harvest"
	_, err = store.ExecContext(t.Context(), `UPDATE sessions SET title = ? WHERE id = ?`, title, damagedChat)
	testutil.FailErr(t, "name the damaged chat", err)
	_, err = store.ExecContext(t.Context(), `UPDATE sessions SET status = 'busy' WHERE id = ?`, busyChat)
	testutil.FailErr(t, "leave a chat busy", err)
	testutil.FailErr(t, "close", app.Close())

	app, err = startRecovered(t, cfg)
	testutil.FailErr(t, "start with damaged records", err)
	left := app.recovery.Unsettled()
	for _, d := range damages {
		if !slices.ContainsFunc(left, func(o bootrecovery.Outcome) bool {
			return slices.ContainsFunc(o.Items, func(item *bootrecovery.ItemError) bool { return item.Kind == d.kind && item.ID == d.id })
		}) {
			t.Errorf("%s %s is not named as unsettled", d.kind, d.id)
		}
	}
	for _, outcome := range left {
		if outcome.Degraded() || outcome.Skipped() {
			t.Errorf("%s ended for one damaged record: %v, blocked by %v", outcome.Name, outcome.Err, outcome.Blocked)
		}
	}
	serve := func(method, path string) []byte {
		response := httptest.NewRecorder()
		request := httptest.NewRequestWithContext(t.Context(), method, path, http.NoBody)
		request.Header.Set("Authorization", "Bearer test-token")
		app.Server.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("%s %s = %d: %s", method, path, response.Code, response.Body.String())
		}
		return response.Body.Bytes()
	}
	var told api.PreflightReport
	testutil.FailErr(t, "read the startup checks", json.Unmarshal(serve(http.MethodGet, "/v1/preflight"), &told))
	i := slices.IndexFunc(told.Probes, func(p api.PreflightProbe) bool { return p.ID == "startup_recovery" })
	if i < 0 || told.Probes[i].Status != "degraded" || !strings.Contains(told.Probes[i].Message, title) {
		t.Errorf("startup checks = %+v, want the chat named by its title", told.Probes)
	}
	bundle := serve(http.MethodGet, "/v1/diagnostics/export")
	archive, err := zip.NewReader(bytes.NewReader(bundle), int64(len(bundle)))
	testutil.FailErr(t, "open the diagnostics bundle", err)
	for _, file := range archive.File {
		content, err := fs.ReadFile(archive, file.Name)
		testutil.FailErr(t, "read "+file.Name, err)
		if bytes.Contains(content, []byte(title)) {
			t.Errorf("%s in the diagnostics bundle holds a chat title", file.Name)
		}
	}
	var status string
	testutil.FailErr(t, "read the busy chat", app.resources.db.QueryRowContext(t.Context(), `SELECT status FROM sessions WHERE id = ?`, busyChat).Scan(&status))
	if status != "idle" {
		t.Errorf("the other chat is %s, want it settled", status)
	}
	var plan, change string
	testutil.FailErr(t, "read the damaged change", app.resources.db.QueryRowContext(t.Context(), `SELECT plan_json, status FROM source_mutations WHERE id = 'damaged-change'`).Scan(&plan, &change))
	if plan != "3" || change != "prepared" {
		t.Errorf("the damaged change is now %q %s, want it as it was", plan, change)
	}
}
