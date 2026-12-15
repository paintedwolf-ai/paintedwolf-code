package prompts

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strconv"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// Kick metadata never carries an absolute host path.
func databaseLocation(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

func DatabaseRootMatches(row map[string]any, ref projectroot.RootRef, kick bool) bool {
	if ref.ID == "" || ref.Label == "" || ref.Variable == "" || ref.Path == "" || row["id"] != ref.ID || row["variable"] != ref.Variable || row["label"] != ref.Label {
		return false
	}
	if kick {
		return row["database_location"] == databaseLocation(ref.Path)
	}
	return row["path"] == ref.Path
}

// A key is advisory only while the exact recipient and mount identity match.
// Use the same path digest as kick rows so no host paths leave the resolver.
type pythonFolder struct{ Profile, ID, Label, Variable, Location string }

func BindPythonFolder(row map[string]any, root projectroot.RootRef, profile string, kick bool) {
	delete(row, "python_folder_candidate")
	if root.PythonVariable() != "" && DatabaseRootMatches(row, root, kick) {
		row["python_folder_candidate"] = pythonFolder{profile, root.ID, root.Label, root.Variable, databaseLocation(root.Path)}
	}
}

func (f pythonFolder) matches(row map[string]any, profile string, standing bool) bool {
	if f.Profile != profile || f.ID == "" || f.ID != row["id"] || f.Label != row["label"] ||
		f.Variable != row["variable"] || row["requires_exact_approval"] == true {
		return false
	}
	if !standing {
		return f.Location == row["database_location"]
	}
	path, _ := row["path"].(string)
	return path != "" && f.Location == databaseLocation(path)
}

// DatabaseCandidate is an input to final projection, never a permission.
// Epoch, identity and route also partition the standing prompt cache.
type DatabaseCandidate struct {
	Discovery                                            DatabaseDiscovery
	Variable                                             string
	Python                                               bool
	Profile, RootID, Label, Namespace, Operand, Basename string
	RootGeneration                                       int64
	Writable                                             bool
}

// CompactHints selects parts of the same pack lesson. None of these
// fields authorizes a program, exposes a variable or supplies prompt text.
type CompactHints struct {
	Callers, Schema, Coverage, Ranking, Scope bool
}

// DatabaseClaim is the only database fact exposed on a workspace row.
// Operand and PythonOperand are already quoted for their respective runtimes.
type DatabaseClaim struct {
	Operand, Namespace                     string
	PythonOperand                          PythonDatabase
	PythonHelp, Index                      bool
	Writable, Purpose, Save, List, Example bool
	Compact                                CompactHints
}

func (c DatabaseCandidate) claim(reader Reader, writable, first bool) DatabaseClaim {
	f := DatabaseClaim{Operand: c.Operand, Writable: writable && c.Writable}
	if !first {
		return f
	}
	switch c.Discovery {
	case DatabaseAbsent, DatabaseUndisclosed, DatabaseNames:
		return f
	case DatabaseIndex:
		f.Index = true
	case DatabasePurpose:
		f.Purpose = true
	case DatabaseCompact, DatabaseNoPurpose, DatabaseNoDiscovery, DatabaseNoCoverage, DatabaseWithExample, DatabaseWithScope, DatabaseDirect:
		f.Compact = CompactHints{
			Callers:  c.Discovery != DatabaseNoPurpose,
			Schema:   c.Discovery != DatabaseNoDiscovery && c.Discovery != DatabaseDirect,
			Coverage: c.Discovery != DatabaseNoCoverage,
			Ranking:  c.Discovery == DatabaseWithExample || c.Discovery == DatabaseWithScope || c.Discovery == DatabaseDirect,
			Scope:    c.Discovery == DatabaseWithScope,
		}
	case DatabaseWorked:
		f.Namespace = c.Namespace

		if c.Python && c.Basename != "" && slices.Contains(reader.Offered(), "python") {
			// Long encoded names are still available through targeted help.
			if len(c.Operand) <= 24 {
				f.PythonOperand = pythonDatabase(c.Namespace, c.Basename)
			} else {
				f.PythonHelp = true
			}
		}
	}
	f.Example = (f.Compact.Ranking || f.Namespace != "") && len(c.Operand) <= 44
	return f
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

// Changes repeat the current inventory and the default discovery command.
// Experimental lessons are confined to the standing workspace block.
func projectRoots(reader Reader, rows []map[string]any, standing bool) []map[string]any {
	query, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	save, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	visible := reader.Valid() && reader.CanReachProgram("sqlite3") && reader.Effects().Allows(query) &&
		toolschema.SchemaAcceptsField(reader.ProjectedSchema("command"), "command")
	writable := visible && reader.Effects().Allows(save) && reader.facts["session_mode"] != "ask"
	out := make([]map[string]any, len(rows))
	python := reader.Valid() && reader.host.PythonServices.Runtime && slices.Contains(reader.offered, "python") &&
		toolschema.SchemaAcceptsField(reader.ProjectedSchema("python"), "code")
	first := -1
	anyWrite := false
	visibleDatabases := 0
	for i, src := range rows {
		row := maps.Clone(src)
		out[i] = row
		c, ok := row["database_candidate"].(DatabaseCandidate)
		folder, _ := row["python_folder_candidate"].(pythonFolder)
		ClearDatabaseClaims(row)
		if python && folder.matches(row, reader.ProfileID(), standing) {
			row["python_folder"] = strconv.Quote(folder.Variable)
			python = false
		}
		if !visible || !ok || c.Discovery == DatabaseAbsent || c.Discovery == DatabaseUndisclosed || c.Profile != reader.ProfileID() || c.RootID == "" || c.RootID != row["id"] || c.Variable == "" || c.Variable != row["variable"] || c.RootGeneration != src["database_root_generation"] || c.Label != row["label"] || c.Operand == "" || c.Namespace == "" || row["requires_exact_approval"] == true {
			continue
		}
		claim := c.claim(reader, writable, first < 0 && (standing || c.Discovery == DatabaseIndex))
		row["database"] = claim
		visibleDatabases++
		if first < 0 {
			first = i
		}
		anyWrite = anyWrite || claim.Writable
	}
	if first >= 0 {
		f := out[first]["database"].(DatabaseClaim)
		f.Save = f.Namespace != "" && anyWrite
		// Listing sibling databases is useful only with multiple visible bindings.
		f.List = f.Namespace != "" && visibleDatabases > 1 && reader.CanReachProgram("ls")
		out[first]["database"] = f
	}
	return out
}

func clearDatabaseIdentity(row map[string]any) {
	delete(row, "id")
	delete(row, "database_location")
}

func projectDatabaseClaims(reader Reader, out map[string]any) {
	if input, present := out["workspace_roots"]; present {
		rows, _ := input.([]map[string]any)
		projected := DatabaseClaims(reader, rows)
		for _, row := range projected {
			clearDatabaseIdentity(row)
		}
		out["workspace_roots"] = projected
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
	projected := projectRoots(reader, rows, false)
	byID := make(map[string]map[string]any, len(projected))
	for _, row := range projected {
		if id, ok := row["id"].(string); ok && id != "" {
			byID[id] = row
		}
		clearDatabaseIdentity(row)
	}
	next := make([]map[string]any, len(items))
	for i, item := range items {
		next[i] = maps.Clone(item)
		clearDatabaseIdentity(next[i])
		ClearDatabaseClaims(next[i])
		if id, ok := item["id"].(string); ok && (item["kind"] == "added" || item["kind"] == "renamed") {
			if target := byID[id]; target != nil && item["label"] == target["label"] && item["variable"] == target["variable"] && target["database"] != nil {
				next[i]["database"] = target["database"]
			}
		}
	}
	if hasAfter {
		out["after"] = projected
	}
	if hasChanges {
		out["changes"] = next
	}
}

// ClearDatabaseClaims removes both cached inputs and rendered claims. A
// delivery that cannot recompute its projection must not retain either.
func ClearDatabaseClaims(row map[string]any) {
	for _, key := range []string{"python_folder", "python_folder_candidate", "database_root_generation", "database_candidate", "database"} {
		delete(row, key)
	}
}
