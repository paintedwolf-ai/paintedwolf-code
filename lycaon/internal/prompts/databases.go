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
	Records        string
	RootGeneration int64
	Writable       bool
}

// DatabaseClaim is the only database fact exposed on a workspace row.
// Operand and Records, the chat's records database, are already quoted for
// the command runtime. Index marks the one row that carries the discovery
// command. On that row, Code reports that the reader can query every table the
// code lesson names, and TextSearch that it can run rg.
type DatabaseClaim struct {
	Operand          string
	Records          string
	Index, Writable  bool
	Code, TextSearch bool
}

// codeTables are the tables named beside the code query.
var codeTables = []string{"definitions", "refs", "calls", "imports", "capabilities"}

// QueriesCode reports whether r can query the tables of the code lesson.
func (r Reader) QueriesCode() bool {
	return !slices.ContainsFunc(codeTables, func(name string) bool { return !r.CanQueryTable(name) })
}

// RecordsClaim is the row of the session records. Subjects name what they hold
// for this reader. Its fields are flat because templates see an embedded struct
// as a nested value.
type RecordsClaim struct {
	Operand  string
	Index    bool
	Subjects []string
}

// PythonDatabase carries independent string literals for an environment key and a path component.
type PythonDatabase struct {
	Namespace, Basename string
}

func pythonDatabase(namespace, basename string) PythonDatabase {
	return PythonDatabase{Namespace: strconv.Quote(namespace), Basename: strconv.Quote(basename)}
}

// WorkspacePythonFacts supplies the same authorized operand and write authority to package help.
func WorkspacePythonFacts(namespace, basename string, writable bool) map[string]any {
	return map[string]any{
		"workspace_operand":  pythonDatabase(namespace, basename),
		"workspace_writable": writable,
	}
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
	visible := reader.view.queriesDatabases()
	writable := visible && reader.Effects().Allows(save) && !reader.AskMode()
	out := make([]map[string]any, len(rows))
	python := reader.Valid() && reader.view.PythonRuntime && slices.Contains(reader.view.Offered, "python") &&
		toolschema.SchemaAcceptsField(reader.ProjectedSchema("python"), "code")
	code, search := visible && reader.QueriesCode(), reader.CanReachProgram("rg")
	first := true
	for i, src := range rows {
		row := maps.Clone(src)
		out[i] = row
		c, ok := row["database_candidate"].(DatabaseCandidate)
		folder, _ := row["python_folder_candidate"].(FolderBinding)
		unread, unchecked := row[databasesUnread] == true, row[folderUnchecked] == true
		ClearDatabaseClaims(row)
		if python && folder.Matches(row, reader.ProfileID(), standing) {
			row["python_folder"] = strconv.Quote(folder.Variable)
			python = false
		}
		if unread && visible && first && row["requires_exact_approval"] != true {
			row[databasesUnread], first = true, false
			continue
		}
		if unchecked && visible && row["requires_exact_approval"] != true {
			row[folderUnchecked] = true
			continue
		}
		if !visible || !ok || !c.Matches(row, reader.ProfileID(), standing) ||
			c.RootGeneration != src["database_root_generation"] || c.Operand == "" {
			continue
		}
		row["database"] = DatabaseClaim{Operand: c.Operand, Records: c.Records, Index: first, Writable: writable && c.Writable, Code: first && code, TextSearch: first && code && search}
		first = false
	}
	return out
}

func (v readerView) queriesDatabases() bool {
	query, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	return toolcontract.CommandLanguageReachable(toolcontract.SessionDatabaseCommand(), v.Held) && v.Effects.Allows(query) &&
		toolschema.SchemaAcceptsField(v.Schemas.byTool["command"], "command")
}

// recordsClaim is the row of the session records, or nil for a reader who can
// query none of them. folders are the projected rows shown above it.
func recordsClaim(reader Reader, folders []map[string]any) *RecordsClaim {
	if reader.view.RecordsDatabase == "" {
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
	setPythonScratch(out, projected)
	delete(out, "records_database")
	delete(out, "records_unreadable")
	if reader.view.RecordsUnreadable && reader.view.queriesDatabases() {
		out["records_unreadable"] = true
	}
	if claim := recordsClaim(reader, projected); claim != nil {
		out["records_database"] = *claim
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

// setPythonScratch names the scratch folder's Python form for a reader whose
// rows show that of a folder.
func setPythonScratch(vars map[string]any, rows []map[string]any) {
	delete(vars, "python_scratch")
	scratch, _ := vars["session_scratch_dir"].(string)
	if scratch != "" && slices.ContainsFunc(rows, func(row map[string]any) bool { return row["python_folder"] != nil }) {
		vars["python_scratch"] = strconv.Quote(projectroot.VirtualScratchLabel)
	}
}

// databasesUnread marks rows whose databases the host failed to read. One
// projected row carries it, since the failure concerns all of them.
const databasesUnread = "databases_unread"

// folderUnchecked marks one row whose folder the host could not check. The
// databases of the other rows are not affected.
const folderUnchecked = "database_folder_unchecked"

// MarkFolderUnchecked records that a failed check, and not an answer, keeps
// the database of this row closed.
func MarkFolderUnchecked(row map[string]any) { row[folderUnchecked] = true }

// MarkDatabasesUnread records that a failed read, and not an answer, left the
// rows without their databases.
func MarkDatabasesUnread(rows []map[string]any) {
	for _, row := range rows {
		row[databasesUnread] = true
	}
}

// databaseRowKeys are the workspace row keys that carry database inputs or
// rendered claims. Each is recomputed for its recipient at delivery.
var databaseRowKeys = []string{"python_folder", "python_folder_candidate", "database_root_generation", "database_candidate", "database", databasesUnread, folderUnchecked}

// ClearDatabaseClaims removes both cached inputs and rendered claims. A
// delivery that cannot recompute its projection must not retain either.
func ClearDatabaseClaims(row map[string]any) {
	for _, key := range databaseRowKeys {
		delete(row, key)
	}
}
