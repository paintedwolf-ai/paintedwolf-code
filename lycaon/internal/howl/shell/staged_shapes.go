package shell

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/celldigest"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"modernc.org/sqlite"
)

// CodeShapeUnsupported is the public refusal code for staged change sets
// whose SQLite shape cannot be reproduced by the changeset publication path.
const CodeShapeUnsupported = "COMMAND_DATABASE_SHAPE_UNSUPPORTED"

// UnsupportedShapeReason is a closed reason from the staged publication shape catalog.
type UnsupportedShapeReason string

const (
	ShapeNullableKey              UnsupportedShapeReason = "nullable_key"
	ShapeWithoutRowIDSchemaChange UnsupportedShapeReason = "without_rowid_schema_change"
	ShapeCrossTableTrigger        UnsupportedShapeReason = "cross_table_trigger"
)

// ShapeSpec defines one entry in the closed unsupported-shape catalog.
type ShapeSpec struct {
	Reason UnsupportedShapeReason
	detect func(ctx context.Context, in *stagedInspect) (object string, matched bool, err error)
}

// UnsupportedShapeCatalog returns the closed catalog of unsupported SQLite
// shapes checked at settlement preflight before anything is promised.
func UnsupportedShapeCatalog() []ShapeSpec {
	return []ShapeSpec{
		{Reason: ShapeNullableKey, detect: detectNullableKey},
		{Reason: ShapeWithoutRowIDSchemaChange, detect: detectWithoutRowIDSchemaChange},
		{Reason: ShapeCrossTableTrigger, detect: detectCrossTableTrigger},
	}
}

// UnsupportedShapeError is returned at preflight when a staged change set
// contains a shape the changeset publication path cannot reproduce exactly.
type UnsupportedShapeError struct {
	Code   string
	Reason UnsupportedShapeReason
	Object string
}

func (e *UnsupportedShapeError) Error() string {
	return fmt.Sprintf("%s (%s: %s)", e.Code, e.Reason, e.Object)
}

func (e *UnsupportedShapeError) Unwrap() error { return fail(Unsupported, e.Error()) }

// ConflictError is returned when publication cannot proceed because the
// destination changed concurrently since staging.
type ConflictError struct {
	Reason             string
	Objects            []string
	ExpectedGeneration int64
	CurrentGeneration  int64
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("staged conflict (%s): %s", e.Reason, strings.Join(e.Objects, ", "))
}

func (e *ConflictError) Unwrap() error { return fail(Stale, e.Error()) }

type schemaObject struct {
	Type    string
	Name    string
	TblName string
	SQL     string
}

type tableInfo struct {
	Name         string
	SQL          string
	WithoutRowID bool
	Columns      []columnInfo
	PKColumns    []columnInfo
	RowCount     int64
}

type columnInfo struct {
	Name    string
	Type    string
	NotNull bool
	PK      int
	Hidden  int
}

type stagedInspect struct {
	dest   *sql.Conn
	staged *sql.Conn
	policy admit.Policy

	destObjs   map[string]schemaObject // key: type + "\x00" + fold(name)
	stagedObjs map[string]schemaObject

	destTables   map[string]tableInfo // key: fold(name)
	stagedTables map[string]tableInfo

	destSeq   map[string]int64
	stagedSeq map[string]int64

	// Evidence of each saved object by folded name.
	destProofs, stagedProofs map[string]objectProof

	droppedTables map[string]bool
	changedTables map[string]bool // tables created, dropped, schema-changed, recreated, or row/seq-changed
}

func inspectStaged(ctx context.Context, dest, staged *sql.Conn, policy admit.Policy, changes StagedChanges) (*stagedInspect, error) {
	in := &stagedInspect{
		dest:          dest,
		staged:        staged,
		policy:        policy,
		droppedTables: map[string]bool{},
		changedTables: map[string]bool{},
	}
	for _, name := range changes.DroppedTables {
		in.droppedTables[schema.Fold(name)] = true
	}
	var err error
	if in.destObjs, err = readSchemaObjects(ctx, dest, policy); err != nil {
		return nil, err
	}
	if in.stagedObjs, err = readSchemaObjects(ctx, staged, policy); err != nil {
		return nil, err
	}
	if in.destTables, err = readTables(ctx, dest, in.destObjs); err != nil {
		return nil, err
	}
	if in.stagedTables, err = readTables(ctx, staged, in.stagedObjs); err != nil {
		return nil, err
	}
	if in.destSeq, err = readAgentSequences(ctx, dest, policy); err != nil {
		return nil, err
	}
	if in.stagedSeq, err = readAgentSequences(ctx, staged, policy); err != nil {
		return nil, err
	}
	if in.destProofs, err = readObjectProofs(ctx, dest, policy); err != nil {
		return nil, err
	}
	if in.stagedProofs, err = readObjectProofs(ctx, staged, policy); err != nil {
		return nil, err
	}
	if err := in.computeChangedTables(ctx); err != nil {
		return nil, err
	}
	return in, nil
}

func readSchemaObjects(ctx context.Context, c *sql.Conn, policy admit.Policy) (map[string]schemaObject, error) {
	rows, err := c.QueryContext(ctx, "SELECT type,name,tbl_name,coalesce(sql,'') FROM main.sqlite_schema WHERE sql IS NOT NULL ORDER BY rowid")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]schemaObject{}
	for rows.Next() {
		var o schemaObject
		if err := rows.Scan(&o.Type, &o.Name, &o.TblName, &o.SQL); err != nil {
			return nil, err
		}
		if policy.Reserved(o.Name) || policy.Reserved(o.TblName) || schema.IsIntentTable(o.Name) || schema.IsIntentTable(o.TblName) {
			continue
		}
		out[o.Type+"\x00"+schema.Fold(o.Name)] = o
	}
	return out, rows.Err()
}

func readTables(ctx context.Context, c *sql.Conn, objs map[string]schemaObject) (map[string]tableInfo, error) {
	out := map[string]tableInfo{}
	for _, o := range objs {
		if o.Type != "table" {
			continue
		}
		ti := tableInfo{Name: o.Name, SQL: o.SQL}
		if err := c.QueryRowContext(ctx, "SELECT wr FROM pragma_table_list WHERE schema='main' AND name=?", o.Name).Scan(&ti.WithoutRowID); err != nil {
			return nil, err
		}
		cols, pkCols, err := readTableColumns(ctx, c, o.Name)
		if err != nil {
			return nil, err
		}
		ti.Columns = cols
		ti.PKColumns = pkCols
		// #nosec G202 -- quote escapes the verified table name.
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM main."+quote(o.Name)).Scan(&ti.RowCount); err != nil {
			return nil, err
		}
		out[schema.Fold(o.Name)] = ti
	}
	return out, nil
}

func readTableColumns(ctx context.Context, c *sql.Conn, tableName string) ([]columnInfo, []columnInfo, error) {
	cols, err := c.QueryContext(ctx, "SELECT name,type,\"notnull\",pk,hidden FROM pragma_table_xinfo(?,'main') ORDER BY cid", tableName)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = cols.Close() }()
	var all, pks []columnInfo
	for cols.Next() {
		var ci columnInfo
		var nn int
		if err := cols.Scan(&ci.Name, &ci.Type, &nn, &ci.PK, &ci.Hidden); err != nil {
			return nil, nil, err
		}
		ci.NotNull = nn != 0
		all = append(all, ci)
		if ci.PK > 0 {
			pks = append(pks, ci)
		}
	}
	return all, pks, cols.Err()
}

func (in *stagedInspect) computeChangedTables(ctx context.Context) error {
	all := map[string]bool{}
	for k := range in.destTables {
		all[k] = true
	}
	for k := range in.stagedTables {
		all[k] = true
	}
	for _, k := range slices.Sorted(maps.Keys(all)) {
		dt, inDest := in.destTables[k]
		st, inStaged := in.stagedTables[k]
		if !inDest || !inStaged || dt.SQL != st.SQL || in.droppedTables[k] || dt.RowCount != st.RowCount {
			in.changedTables[k] = true
			continue
		}
		if in.destSeq[dt.Name] != in.stagedSeq[st.Name] {
			in.changedTables[k] = true
			continue
		}
		same, err := tablesEqual(ctx, in.dest, in.staged, dt)
		if err != nil {
			return err
		}
		if !same {
			in.changedTables[k] = true
		}
	}
	return nil
}

func tablesEqual(ctx context.Context, a, b *sql.Conn, ti tableInfo) (bool, error) {
	rowsA, err := tableRowSnapshot(ctx, a, ti, "")
	if err != nil {
		return false, err
	}
	rowsB, err := tableRowSnapshot(ctx, b, ti, "")
	if err != nil {
		return false, err
	}
	return slices.Equal(rowsA, rowsB), nil
}

func tableRowSnapshot(ctx context.Context, c *sql.Conn, ti tableInfo, where string) ([]string, error) {
	cols, err := storedColumns(ctx, c, ti.Name)
	if err != nil {
		return nil, err
	}
	return rowDigests(ctx, c, ti.Name, cols, where)
}

// rowDigests returns one sorted digest per row over the storage class and
// exact bytes of each selected column. Unary plus stops the driver from
// converting values by declared type.
func rowDigests(ctx context.Context, c *sql.Conn, table string, cols []string, where string) ([]string, error) {
	// #nosec G202 -- quote and storedColumns escape identifiers; where uses quoted column names.
	query := "SELECT +" + strings.Join(cols, ",+") + " FROM main." + quote(table)
	if where != "" {
		query += " WHERE " + where
	}
	rows, err := c.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	d := celldigest.Stream{Hash: sha256.New()}
	dest := make([]any, len(cols))
	for i := range dest {
		dest[i] = d
	}
	var out []string
	for rows.Next() {
		d.Reset()
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		out = append(out, string(d.Sum(nil)))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Sort(out)
	return out, nil
}

func (in *stagedInspect) checkShapes(ctx context.Context) error {
	for _, spec := range UnsupportedShapeCatalog() {
		obj, matched, err := spec.detect(ctx, in)
		if err != nil {
			return err
		}
		if matched {
			return &UnsupportedShapeError{
				Code:   CodeShapeUnsupported,
				Reason: spec.Reason,
				Object: obj,
			}
		}
	}
	return nil
}

// detectNullableKey detects a rowid table with a declared PRIMARY KEY
// (single-column or composite) that has a nullable column holding NULL in a
// changed row. It reads directly from the base and staged images, never the
// exported changeset.
func detectNullableKey(ctx context.Context, in *stagedInspect) (string, bool, error) {
	for _, k := range slices.Sorted(maps.Keys(in.changedTables)) {
		st, inStaged := in.stagedTables[k]
		dt, inDest := in.destTables[k]
		var target tableInfo
		switch {
		case inStaged && !st.WithoutRowID && len(st.PKColumns) > 0:
			target = st
		case inDest && !dt.WithoutRowID && len(dt.PKColumns) > 0:
			target = dt
		default:
			continue
		}
		var nullPreds []string
		for _, pk := range target.PKColumns {
			if !pk.NotNull {
				nullPreds = append(nullPreds, quote(pk.Name)+" IS NULL")
			}
		}
		if len(nullPreds) == 0 {
			continue
		}
		where := strings.Join(nullPreds, " OR ")
		var stagedNulls, destNulls []string
		var err error
		if inStaged && !st.WithoutRowID {
			stagedNulls, err = tableRowSnapshot(ctx, in.staged, st, where)
			if err != nil {
				return "", false, err
			}
		}
		if inDest && !dt.WithoutRowID && samePKNames(dt, target) {
			destNulls, err = tableRowSnapshot(ctx, in.dest, dt, where)
			if err != nil {
				return "", false, err
			}
		}
		if !slices.Equal(destNulls, stagedNulls) {
			return target.Name, true, nil
		}
	}
	return "", false, nil
}

func samePKNames(a, b tableInfo) bool {
	if len(a.PKColumns) != len(b.PKColumns) {
		return false
	}
	for i := range a.PKColumns {
		if schema.Fold(a.PKColumns[i].Name) != schema.Fold(b.PKColumns[i].Name) {
			return false
		}
	}
	return true
}

// detectWithoutRowIDSchemaChange detects a WITHOUT ROWID table whose schema
// changed in the invocation.
func detectWithoutRowIDSchemaChange(_ context.Context, in *stagedInspect) (string, bool, error) {
	for _, k := range slices.Sorted(maps.Keys(in.destTables)) {
		dt := in.destTables[k]
		st, inStaged := in.stagedTables[k]
		if !inStaged {
			continue
		}
		if (dt.WithoutRowID || st.WithoutRowID) && dt.SQL != st.SQL {
			return st.Name, true, nil
		}
	}
	return "", false, nil
}

// detectCrossTableTrigger detects a trigger on a changed table that writes
// another table, using SQLite's own statement preparation and authorizer.
func detectCrossTableTrigger(ctx context.Context, in *stagedInspect) (string, bool, error) {
	for _, k := range slices.Sorted(maps.Keys(in.changedTables)) {
		if st, ok := in.stagedTables[k]; ok && hasTriggerOn(in.stagedObjs, k) {
			cross, err := triggerWritesOtherTable(ctx, in.staged, st)
			if err != nil {
				return "", false, err
			}
			if cross {
				return st.Name, true, nil
			}
		}
		if dt, ok := in.destTables[k]; ok && hasTriggerOn(in.destObjs, k) {
			cross, err := triggerWritesOtherTable(ctx, in.dest, dt)
			if err != nil {
				return "", false, err
			}
			if cross {
				return dt.Name, true, nil
			}
		}
	}
	return "", false, nil
}

func hasTriggerOn(objs map[string]schemaObject, tableFold string) bool {
	for _, o := range objs {
		if o.Type == "trigger" && schema.Fold(o.TblName) == tableFold {
			return true
		}
	}
	return false
}

func triggerWritesOtherTable(ctx context.Context, c *sql.Conn, ti tableInfo) (bool, error) {
	tableFold := schema.Fold(ti.Name)
	var cross bool
	auth := func(code sqlite.AuthorizerActionCode, x, _ string, _ string, origin string) sqlite.AuthorizerReturnCode {
		if origin != "" && (code == sqlite.AuthInsert || code == sqlite.AuthUpdate || code == sqlite.AuthDelete) && schema.Fold(x) != tableFold {
			cross = true
		}
		return sqlite.AuthorizerOK
	}
	if err := sqlconn.Authorize(c, auth); err != nil {
		return false, err
	}
	defer func() { _ = sqlconn.Authorize(c, nil) }()

	stmts := []string{
		"INSERT INTO main." + quote(ti.Name) + " DEFAULT VALUES",
		"DELETE FROM main." + quote(ti.Name),
	}
	var sets []string
	for _, col := range ti.Columns {
		if col.Hidden == 0 {
			q := quote(col.Name)
			sets = append(sets, q+"="+q)
		}
	}
	if len(sets) > 0 {
		stmts = append(stmts, "UPDATE main."+quote(ti.Name)+" SET "+strings.Join(sets, ","))
	}
	for _, text := range stmts {
		func() {
			stmt, err := c.PrepareContext(ctx, text)
			if err != nil {
				return
			}
			defer func() { _ = stmt.Close() }()
		}()
		if cross {
			return true, nil
		}
	}
	return false, nil
}
