package db

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
)

// watchPlace says which projects can see a changed row of a watched table. A
// table without one reaches every project: history_pruned_bodies names one
// project for a scan that others may show, and the event log names none.
type watchPlace struct {
	// column identifies the place: a project, a folder, or the row that
	// resolve reads it from.
	column string
	// resolve selects the place for a value of column.
	resolve string
	// folder marks a place that is a folder. Several projects may hold it.
	folder bool
	// unreferenced marks rows that nobody sees until resolve finds them.
	unreferenced bool
}

const (
	projectOfJob     = `SELECT project_id FROM worker_jobs WHERE id = ?1`
	projectOfRun     = `SELECT project_id FROM workflow_runs WHERE id = ?1`
	projectOfSession = `SELECT project_id FROM sessions WHERE id = ?1`
	projectOfWorker  = `SELECT project_id FROM workers WHERE id = ?1`
)

var watchPlaces = map[string]watchPlace{
	"checkpoints":               {column: "project_id"},
	"project_promotions":        {column: "project_id"},
	"source_command_windows":    {column: "project_id"},
	"source_effects":            {column: "project_id"},
	"source_git_transitions":    {column: "project_id"},
	"source_operations":         {column: "project_id"},
	"source_text_contributions": {column: "project_id"},
	"source_versions":           {column: "project_id"},
	"wait_leases":               {column: "project_id"},
	"worker_jobs":               {column: "project_id"},
	"workers":                   {column: "project_id"},
	"workflow_runs":             {column: "project_id"},

	"findings":              {column: "session_id", resolve: projectOfSession},
	"process_runs":          {column: "session_id", resolve: projectOfSession},
	"scan_requests":         {column: "session_id", resolve: projectOfSession},
	"session_scan_bindings": {column: "session_id", resolve: projectOfSession},
	"session_source_turns":  {column: "session_id", resolve: projectOfSession},
	"session_workflows":     {column: "session_id", resolve: projectOfSession},
	"task_event_watermarks": {column: "session_id", resolve: projectOfSession},

	"worker_message_blocks":         {column: "worker_id", resolve: projectOfWorker},
	"worker_message_reads":          {column: "worker_id", resolve: projectOfWorker},
	"worker_message_replies":        {column: "worker_id", resolve: projectOfWorker},
	"worker_messages":               {column: "worker_id", resolve: projectOfWorker},
	"worker_reply_requests":         {column: "worker_id", resolve: projectOfWorker},
	"worker_result_dispositions":    {column: "worker_id", resolve: projectOfWorker},
	"worker_round_openings":         {column: "worker_id", resolve: projectOfWorker},
	"worker_rounds":                 {column: "worker_id", resolve: projectOfWorker},
	"worker_workspace_preparations": {column: "worker_id", resolve: projectOfWorker},

	"landed_changes":       {column: "worker_job_id", resolve: projectOfJob},
	"worker_decision_log":  {column: "job_id", resolve: projectOfJob},
	"worker_decisions":     {column: "job_id", resolve: projectOfJob},
	"worker_prerequisites": {column: "worker_job_id", resolve: projectOfJob},
	"worker_results":       {column: "worker_job_id", resolve: projectOfJob},
	"worker_stops":         {column: "worker_job_id", resolve: projectOfJob},

	"workflow_review_assignments": {column: "run_id", resolve: projectOfRun},
	"workflow_review_subjects":    {column: "run_id", resolve: projectOfRun},
	"workflow_run_manifests":      {column: "run_id", resolve: projectOfRun},
	"workflow_scan_bindings":      {column: "workflow_run_id", resolve: projectOfRun},

	"source_effect_contributions": {column: "effect_id", resolve: `SELECT project_id FROM source_effects WHERE id = ?1`},
	"source_blob_objects": {
		column: "sha256", unreferenced: true,
		resolve: `SELECT DISTINCT project_id FROM source_versions WHERE content_sha256 = ?1 AND content_sha256 != ''`,
	},

	"code_scans":               {column: "canonical_path", folder: true},
	"scan_finding_events":      {column: "canonical_path", folder: true},
	"scan_finding_sets":        {column: "canonical_path", folder: true},
	"scan_series":              {column: "canonical_path", folder: true},
	"security_full_passes":     {column: "canonical_path", folder: true},
	"assessment_scan_bindings": {column: "scan_id", folder: true, resolve: `SELECT canonical_path FROM code_scans WHERE id = ?1`},
	"scan_run_facts":           {column: "scan_id", folder: true, resolve: `SELECT canonical_path FROM code_scans WHERE id = ?1`},
	"scan_finding_rollups":     {column: "finding_set_id", folder: true, resolve: `SELECT canonical_path FROM scan_finding_sets WHERE id = ?1`},
	"scan_finding_entries":     {column: "finding_set_id", folder: true, resolve: `SELECT canonical_path FROM scan_finding_sets WHERE id = ?1`},
}

// watchPlaceLimit bounds the places one transaction notes for a table. Beyond
// it the change reaches every project.
const watchPlaceLimit = 64

// touchedPlaces are the values of a table's place column in the rows that the
// open transaction changed.
type touchedPlaces struct {
	values map[string]bool
	// unknown is set when a row's place could not be noted.
	unknown bool
}

// changedRow reads the leading columns of the row a statement changes.
type changedRow interface {
	Old(dest ...any) error
	New(dest ...any) error
}

// placeColumns finds each place column's position, which the hook needs and
// may not query. A change of the schema can move it.
type placeColumns struct {
	schemaVersion int64
	position      map[string]int
}

func (c *workConn) notePlace(table, op string, row changedRow) {
	if _, narrowed := watchPlaces[table]; !narrowed || !c.revTracker.isWatched(table) {
		return
	}
	touched := c.places[table]
	if touched == nil {
		touched = &touchedPlaces{values: map[string]bool{}}
		if c.places == nil {
			c.places = map[string]*touchedPlaces{}
		}
		c.places[table] = touched
	}
	if touched.unknown {
		return
	}
	position, known := c.placeColumns.position[table]
	if !known {
		touched.unknown = true
		return
	}
	note := func(read func(...any) error) {
		columns := make([]any, position+1)
		if err := read(columns...); err != nil {
			touched.unknown = true
			return
		}
		value, _ := columns[position].(string)
		if value == "" || !touched.values[value] && len(touched.values) == watchPlaceLimit {
			touched.unknown = true
			return
		}
		touched.values[value] = true
	}
	if op != "insert" {
		note(row.Old)
	}
	if op != "delete" {
		note(row.New)
	}
}

// changePlace is a project, or a folder that projects hold. The zero value
// stands for every project.
type changePlace struct{ project, folder string }

// placesOf resolves where the open transaction's rows of table can be seen.
// None means that nobody can see them yet.
func (c *workConn) placesOf(ctx context.Context, table string) ([]changePlace, error) {
	everywhere := []changePlace{{}}
	place, narrowed := watchPlaces[table]
	touched := c.places[table]
	if !narrowed || touched == nil || touched.unknown {
		return everywhere, nil
	}
	found := map[string]bool{}
	for _, value := range slices.Sorted(maps.Keys(touched.values)) {
		if place.resolve == "" {
			found[value] = true
			continue
		}
		resolved, err := c.queryColumn(ctx, place.resolve, value)
		if err != nil {
			return nil, fmt.Errorf("find who sees a change of %s: %w", table, err)
		}
		if len(resolved) == 0 && !place.unreferenced {
			// The row it belonged to is gone.
			return everywhere, nil
		}
		for _, v := range resolved {
			name, _ := v.(string)
			if name == "" {
				return everywhere, nil
			}
			found[name] = true
		}
	}
	places := make([]changePlace, 0, len(found))
	for _, name := range slices.Sorted(maps.Keys(found)) {
		if place.folder {
			places = append(places, changePlace{folder: name})
		} else {
			places = append(places, changePlace{project: name})
		}
	}
	return places, nil
}

// checkPlaceColumns looks the positions up again when the schema changed since
// they were read. What was noted with the old ones is then unknown.
func (c *workConn) checkPlaceColumns(ctx context.Context) error {
	version, err := c.queryColumn(ctx, `PRAGMA schema_version`)
	if err != nil {
		return err
	}
	if len(version) != 1 {
		return fmt.Errorf("schema version: %d rows", len(version))
	}
	current, _ := version[0].(int64)
	if c.placeColumns.position != nil && current == c.placeColumns.schemaVersion {
		return nil
	}
	for _, touched := range c.places {
		touched.unknown = true
	}
	position := map[string]int{}
	for table, place := range watchPlaces {
		if !c.revTracker.isWatched(table) {
			continue
		}
		found, err := c.queryColumn(ctx, `SELECT cid FROM pragma_table_info(?1) WHERE name = ?2`, table, place.column)
		if err != nil {
			return err
		}
		if len(found) == 1 {
			if cid, ok := found[0].(int64); ok {
				position[table] = int(cid)
			}
		}
	}
	c.placeColumns = placeColumns{schemaVersion: current, position: position}
	return nil
}

// queryColumn returns the first column of every row, inside the open
// transaction.
func (c *workConn) queryColumn(ctx context.Context, query string, args ...string) (values []driver.Value, err error) {
	named := make([]driver.NamedValue, len(args))
	for i, arg := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: arg}
	}
	rows, err := c.inner.QueryContext(ctx, query, named)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	row := make([]driver.Value, len(rows.Columns()))
	for {
		if err := rows.Next(row); errors.Is(err, io.EOF) {
			return values, nil
		} else if err != nil {
			return nil, err
		}
		values = append(values, row[0])
	}
}
