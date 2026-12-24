package prompts

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strconv"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// Kick metadata never carries an absolute host path.
func databaseLocation(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

// FolderBinding records the recipient and live mount identity. Its location
// digest can be compared with a kick without storing the host path.
type FolderBinding struct{ Profile, RootID, Label, Variable, Location string }

func BindFolder(root projectroot.RootRef, profile string) FolderBinding {
	if root.Path == "" || root.Outside {
		return FolderBinding{}
	}
	return FolderBinding{profile, root.ID, root.Label, root.Variable, databaseLocation(root.Path)}
}

func (f FolderBinding) Matches(row map[string]any, profile string, standing bool) bool {
	if f.Profile != profile || f.RootID == "" || f.RootID != row["id"] || f.Label == "" || f.Label != row["label"] ||
		f.Variable == "" || f.Variable != row["variable"] || row["requires_exact_approval"] == true {
		return false
	}
	if !standing {
		return f.Location != "" && f.Location == row["database_location"]
	}
	path, _ := row["path"].(string)
	return path != "" && f.Location == databaseLocation(path)
}

// DatabaseCandidate is an input to final projection, never a permission.
// Epoch and identity also partition the standing prompt cache.
type DatabaseCandidate struct {
	FolderBinding
	Operand        string
	RootGeneration int64
	Writable       bool
}

// DatabaseClaim is the only database fact exposed on a workspace row.
// Operand is already quoted for the command runtime. Index marks the
// one row that carries the discovery command.
type DatabaseClaim struct {
	Operand         string
	Index, Writable bool
}

// RecordsClaim is the row of the session records. Subjects name what they hold
// for this reader. Its fields are flat because templates see an embedded struct
// as a nested value.
type RecordsClaim struct {
	Operand  string
	Index    bool
	Subjects []string
}

// DatabasesClaim selects the explanation below the listed databases. Folders
// reports a folder's database among them, Python that the help on opening them
// can run.
type DatabasesClaim struct {
	Folders, Python bool
}

// PythonDatabase carries independent string literals for an environment key and a path component.
type PythonDatabase struct {
	Namespace, Basename string
}

func pythonDatabase(namespace, basename string) PythonDatabase {
	return PythonDatabase{Namespace: strconv.Quote(namespace), Basename: strconv.Quote(basename)}
}

// WorkspacePythonFacts supplies the same authorized operand to package help.
func WorkspacePythonFacts(namespace, basename string) map[string]any {
	return map[string]any{"workspace_operand": pythonDatabase(namespace, basename)}
}

// DatabaseClaims applies the actual request's projected command effects. The
// caller's narrower root policy wins independently for each visible root.
func DatabaseClaims(reader Reader, rows []map[string]any) []map[string]any {
	return projectRoots(reader, rows, true)
}

// The standing block and change notices share one projection, so a
// notice repeats the current inventory and the discovery command only.
func projectRoots(reader Reader, rows []map[string]any, standing bool) []map[string]any {
	save, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	visible := queriesDatabases(reader)
	writable := visible && reader.Effects().Allows(save) && reader.view.Facts["session_mode"] != "ask"
	out := make([]map[string]any, len(rows))
	python := reader.Valid() && reader.view.PythonRuntime && slices.Contains(reader.view.Offered, "python") &&
		toolschema.SchemaAcceptsField(reader.ProjectedSchema("python"), "code")
	first := true
	for i, src := range rows {
		row := maps.Clone(src)
		out[i] = row
		c, ok := row["database_candidate"].(DatabaseCandidate)
		folder, _ := row["python_folder_candidate"].(FolderBinding)
		ClearDatabaseClaims(row)
		if python && folder.Matches(row, reader.ProfileID(), standing) {
			row["python_folder"] = strconv.Quote(folder.Variable)
			python = false
		}
		if !visible || !ok || !c.Matches(row, reader.ProfileID(), standing) ||
			c.RootGeneration != src["database_root_generation"] || c.Operand == "" {
			continue
		}
		row["database"] = DatabaseClaim{Operand: c.Operand, Index: first, Writable: writable && c.Writable}
		first = false
	}
	return out
}

func queriesDatabases(reader Reader) bool {
	query, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	return reader.Valid() && reader.CanReachProgram("sqlite3") && reader.Effects().Allows(query) &&
		toolschema.SchemaAcceptsField(reader.ProjectedSchema("command"), "command")
}

// recordsClaim is the row of the session records, or nil for a reader who can
// query none of them. folders are the projected rows shown above it.
func recordsClaim(reader Reader, folders []map[string]any) *RecordsClaim {
	if !queriesDatabases(reader) || reader.view.RecordsDatabase == "" {
		return nil
	}
	subjects := recordrelations.Subjects(reader.view.ReadableTables)
	if len(subjects) == 0 {
		return nil
	}
	discovery := !slices.ContainsFunc(folders, func(row map[string]any) bool {
		claim, ok := row["database"].(DatabaseClaim)
		return ok && claim.Index
	})
	return &RecordsClaim{Operand: reader.view.RecordsDatabase, Index: discovery, Subjects: subjects}
}

// databasesClaim describes the databases listed for reader, or nothing when none
// is. Python opens them only where a folder is attached.
func databasesClaim(reader Reader, folders []map[string]any, records bool) *DatabasesClaim {
	listed := slices.ContainsFunc(folders, func(row map[string]any) bool {
		_, ok := row["database"].(DatabaseClaim)
		return ok
	})
	if !listed && !records {
		return nil
	}
	return &DatabasesClaim{
		Folders: listed,
		Python: listed && reader.view.PythonRuntime && slices.Contains(reader.view.Offered, "python") &&
			toolschema.SchemaAcceptsField(reader.ProjectedSchema("python"), "module"),
	}
}

func clearDatabaseIdentity(row map[string]any) {
	delete(row, "id")
	delete(row, "database_location")
}

func projectDatabaseClaims(reader Reader, out map[string]any) {
	var projected []map[string]any
	if input, present := out["workspace_roots"]; present {
		rows, _ := input.([]map[string]any)
		projected = DatabaseClaims(reader, rows)
		for _, row := range projected {
			clearDatabaseIdentity(row)
		}
		out["workspace_roots"] = projected
	}
	delete(out, "records_database")
	delete(out, "record_rules_unreadable")
	if reader.view.RecordRulesUnreadable && queriesDatabases(reader) {
		out["record_rules_unreadable"] = true
	}
	delete(out, "databases")
	records := recordsClaim(reader, projected)
	if records != nil {
		out["records_database"] = *records
	}
	if claim := databasesClaim(reader, projected, records != nil); claim != nil {
		out["databases"] = *claim
	}
	if out["root_notice"] != true {
		return
	}
	delete(out, "root_notice")
	for _, key := range []string{"active_root", "new_primary"} {
		if raw, present := out[key]; present {
			src, _ := raw.(map[string]any)
			row := maps.Clone(src)
			clearDatabaseIdentity(row)
			ClearDatabaseClaims(row)
			out[key] = row
		}
	}
	after, hasAfter := out["after"]
	changes, hasChanges := out["changes"]
	if !hasAfter && !hasChanges {
		return
	}
	// Only a complete, typed notice can carry newly derived claims.
	rows, validRows := after.([]map[string]any)
	items, validItems := changes.([]map[string]any)
	if !validRows || !validItems {
		reader = Reader{}
	}
	current := projectRoots(reader, rows, false)
	for _, row := range current {
		clearDatabaseIdentity(row)
	}
	next := make([]map[string]any, len(items))
	for i, item := range items {
		next[i] = maps.Clone(item)
		clearDatabaseIdentity(next[i])
		ClearDatabaseClaims(next[i])
	}
	if hasAfter {
		out["after"] = current
	}
	if hasChanges {
		out["changes"] = next
	}
}

// databaseRowKeys are the workspace row keys that carry database inputs or
// rendered claims. Each is recomputed for its recipient at delivery.
var databaseRowKeys = []string{"python_folder", "python_folder_candidate", "database_root_generation", "database_candidate", "database"}

// ClearDatabaseClaims removes both cached inputs and rendered claims. A
// delivery that cannot recompute its projection must not retain either.
func ClearDatabaseClaims(row map[string]any) {
	for _, key := range databaseRowKeys {
		delete(row, key)
	}
}
