package sqlschema

import (
	"go/ast"
	"go/token"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/wirespec"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/outbox"
)

var schema = invariants.File(invariants.SchemaPath)

var schemaRules = []invariants.Invariant{
	{Name: "session-delete-has-one-write-path", Claim: "Session deletion statements live in the one deletion implementation.", Anchors: []invariants.Anchor{invariants.Func("internal/db", "DeleteSessionTreeOnly")}, Exempt: []invariants.Exemption{
		{Key: "internal/db/session_delete.go:DeleteSessionTreeOnly", Reason: "owns the transaction that deletes a session and records reclamation"},
	}, Check: sessionDeleteHasOneWritePath},
	{Name: "no-trigger-writes-the-event-outbox", Claim: "Only explicit writers populate the event outbox.", Anchors: []invariants.Anchor{schema}, Check: noTriggerWritesTheOutbox},
	{Name: "event-tables-have-no-inserting-triggers", Claim: "Event tables have no triggers that insert rows.", Anchors: []invariants.Anchor{schema}, Check: eventTablesHaveNoInsertingTriggers},
	{Name: "record-stamps-are-never-domain-time", Claim: "Domain chronology comes from event timestamps rather than record or file update stamps.", Anchors: []invariants.Anchor{schema}, Exempt: stampAgedCaches, Check: recordStampsAreNeverDomainTime},
	{Name: "no-inline-ddl-in-internal-db", Claim: "Schema definitions live in migrations and schema files outside Go code.", Anchors: []invariants.Anchor{schema}, Exempt: []invariants.Exemption{
		{Key: "internal/db/migrations/recovery_format.go", Reason: "registered conversion of two frozen prerelease table layouts into the current schema"},
		{Key: "internal/db/migrations/authority_kinds.go", Reason: "a registered migration step that rebuilds chat_grants with re-encoded authority rows"},
		{Key: "internal/db/migrations/retire.go", Reason: "a registered migration step; migrations are where a released schema changes"},
	}, Check: noInlineDDLInInternalDB},
	{Name: "person-columns-are-keyed-constrained-and-indexed", Claim: "Person columns have foreign keys and leading indexes and constrain nullable references.", Anchors: []invariants.Anchor{schema}, Check: personColumnsAreKeyedConstrainedAndIndexed},
	{Name: "person-actor-vocabulary-names-the-person", Claim: "Actor values that designate a person have a corresponding person reference.", Anchors: []invariants.Anchor{schema}, Exempt: derivedPersonTables, Check: personActorVocabularyNamesThePerson},
	{Name: "every-table-declares-its-lifetime", Claim: "Each table declares its lifetime and a cascading reference to its owner when required.", Anchors: []invariants.Anchor{schema}, Check: everyTableDeclaresItsLifetime},
	{Name: "enum-columns-match-go", Claim: "Schema constraints admit exactly the declared Go enum values.", Anchors: []invariants.Anchor{schema}, Check: enumColumnsMatchGo},
}

// SQLite reports object names without source positions. Anchor a finding
// to the defining statement in the schema that was loaded.
func schemaObject(r *invariants.Run, kind, name, key string) snib.InputSite {
	text := r.Text(invariants.SchemaPath)
	pattern := `(?im)^[ \t]*CREATE\s+` + kind + `\s+(?:IF\s+NOT\s+EXISTS\s+)?["\[]?` + regexp.QuoteMeta(name) + `\b`
	at := regexp.MustCompile(pattern).FindStringIndex(text)
	if at == nil {
		r.Fatalf("cannot locate %s %s in schema.sql", kind, name)
	}
	return invariants.TextSite(invariants.SchemaPath, text, at[0], key)
}

// Session deletion spans rows without shared foreign keys. Only the
// deletion transaction may issue these statements.
func sessionDeleteHasOneWritePath(r *invariants.Run) {
	statements := regexp.MustCompile(`(?i)DELETE\s+FROM\s+(sessions\s+WHERE|evidence_index\s+WHERE\s+session_id\s*=)`)
	for _, f := range r.GoFiles(invariants.Production, "internal", "pkg") {
		for _, match := range statements.FindAllIndex(f.Bytes(), -1) {
			pos := r.Go().Fset.File(f.Syntax().Pos()).Pos(match[0])
			r.ReportAt(pos, f.Site(pos), "deletes sessions outside db.DeleteSessionTreeOnly")
		}
	}
	for _, f := range r.Tree("lycaon/internal", ".sql") {
		for _, match := range statements.FindAllStringIndex(f.Text(), -1) {
			file := "lycaon/internal/" + f.Rel
			r.ReportInput(invariants.TextSite(file, f.Text(), match[0], file), "deletes sessions outside db.DeleteSessionTreeOnly")
		}
	}
}

// Events for durable entities are enqueued in Go, inside the transaction
// that makes the mutation durable, never from a trigger.
func noTriggerWritesTheOutbox(r *invariants.Run) {
	for _, trigger := range outbox.Triggers(r) {
		if strings.Contains(strings.ToLower(trigger.SQL), "event_outbox") {
			r.ReportInput(schemaObject(r, "TRIGGER", trigger.Name, trigger.Name), "trigger %s writes event_outbox", trigger.Name)
		}
	}
}

// housekeepingTables maintain internal storage beside an announced write.
var housekeepingTables = map[string]bool{
	"content_blob_reclaim_queue":     true,
	"source_blob_reclaim_queue":      true,
	"artifact_gc_queue":              true,
	"checkpoint_resolution_ordinals": true,
	"session_source_turns":           true, // permanent attribution allocation accompanies the announced message insert
}

// A trigger on an event table may maintain search indexes and reclamation
// queues, never insert rows of its own.
func eventTablesHaveNoInsertingTriggers(r *invariants.Run) {
	events := outbox.EventTables(r)
	for _, trigger := range outbox.Triggers(r) {
		if !events[trigger.Table] {
			continue
		}
		for _, into := range outbox.TriggerInserts(trigger.SQL) {
			if !strings.Contains(into, "_fts") && !housekeepingTables[into] {
				r.ReportInput(schemaObject(r, "TRIGGER", trigger.Name, trigger.Name), "trigger %s on event table %s inserts into %s", trigger.Name, trigger.Table, into)
			}
		}
	}
}

// stampAgedCaches are rebuildable caches that may order or age their own
// entries by a record stamp, keyed by internal directory, and the file whose
// mtime check shows a file was written after its record.
var stampAgedCaches = []invariants.Exemption{
	{Key: "internal/blobstore", Reason: "reclaims unreferenced blobs past a grace period"},
	{Key: "internal/debugretention", Reason: "prunes debug captures by age"},
	{Key: "internal/sourceblob", Reason: "reclaims unreferenced blobs past a grace period"},
	{Key: "internal/sourcecatalog", Reason: "retires unused index generations"},
	{Key: "internal/webindex", Reason: "evicts the least recently refreshed cached pages"},
	{Key: "internal/layeredfs/working_resume.go", Reason: "a view's backing file written after its last working-log record; it orders nothing"},
}

var (
	orderByUpdatedAt = regexp.MustCompile(`(?i)\bORDER\s+BY\b[^;\x60]*?\bupdated_at\b`)
	rangeOnUpdatedAt = regexp.MustCompile(`(?i)\b([a-zA-Z0-9_.]+\.)?updated_at\s*[<>]`)
	modTimeCompare   = regexp.MustCompile(`\.ModTime\(\)\.(Before|After)\(`)
)

// A record stamp (updated_at, a file mtime) is never domain time.
func recordStampsAreNeverDomainTime(r *invariants.Run) {
	check := func(rel string, text string, patterns ...*regexp.Regexp) {
		for _, pattern := range patterns {
			if m := pattern.FindStringIndex(text); m != nil && !exemptCache(r, rel) {
				r.ReportInput(invariants.TextSite("lycaon/"+rel, text, m[0], rel), "uses a record stamp as domain time: %s", text[m[0]:m[1]])
			}
		}
	}
	for _, f := range r.GoFiles(invariants.Production, "internal") {
		check(f.Rel, string(f.Bytes()), orderByUpdatedAt, rangeOnUpdatedAt, modTimeCompare)
	}
	for _, f := range r.Tree("lycaon/internal", ".sql") {
		check("internal/"+f.Rel, f.Text(), orderByUpdatedAt, rangeOnUpdatedAt)
	}
}

// exemptCache reports a stamp-aged cache directory or file covering rel.
func exemptCache(r *invariants.Run, rel string) bool {
	parts := strings.Split(rel, "/")
	return len(parts) > 1 && r.Exempt(parts[0]+"/"+parts[1]) || r.Exempt(rel)
}

// The schema lives in schema.sql and migrations, never in internal/db Go.
func noInlineDDLInInternalDB(r *invariants.Run) {
	for _, f := range r.GoFiles(func(f *invariants.GoFile) bool {
		base := f.Rel[strings.LastIndexByte(f.Rel, '/')+1:]
		return !f.IsTest && !strings.HasSuffix(base, ".sql.go") && base != "models.go"
	}, "internal/db") {
		ast.Inspect(f.Syntax(), func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			for _, ddl := range []string{"ALTER TABLE", "CREATE TABLE", "CREATE INDEX", "DROP COLUMN"} {
				if strings.Contains(lit.Value, ddl) {
					r.ReportAt(lit.Pos(), f.Rel, "contains %q, edit schema.sql instead", ddl)
					break
				}
			}
			return true
		})
	}
}

type enumColumn struct {
	table, column string
	items         []snib.Item
}

// A column can store only a subset of an enum. Point back to the row
// selecting that subset, even when the schema is a test fixture.
func storedValues(table, column string, values []string) enumColumn {
	_, _, line, _ := runtime.Caller(1)
	row := enumColumn{table: table, column: column}
	for _, value := range values {
		row.items = append(row.items, snib.InputItem(snib.InputSite{
			File: "lycaon/test/contract/invariants/sqlschema/schema.go", Line: line, Key: value,
		}))
	}
	return row
}

var enumColumns = []enumColumn{
	storedValues("people", "role", wirespec.GoEnumValues(api.PersonRoleOwner)),
	storedValues("sessions", "posture", wirespec.GoEnumValues(api.SessionPostureSpec, api.SessionPostureVet, api.SessionPostureOrchestrate, api.SessionPostureBuild)),
	storedValues("sessions", "status", wirespec.GoEnumValues(api.SessionStatusPreparing, api.SessionStatusIdle, api.SessionStatusBusy, api.SessionStatusError)),
	storedValues("messages", "role", wirespec.GoEnumValues(api.MessageRoleUser, api.MessageRoleAssistant, api.MessageRoleTool, api.MessageRoleSystem)),
	storedValues("worker_jobs", "status", wirespec.GoEnumValues(api.AllWorkerStatusValues()...)),
	storedValues("worker_jobs", "spawn_reason", wirespec.GoEnumValues(api.SpawnReasonInitial, api.SpawnReasonRetry, api.SpawnReasonHumanRequest, api.SpawnReasonCloseout)),
	storedValues("worker_jobs", "execution_target", wirespec.GoEnumValues(api.ExecutionTargetLocal, api.ExecutionTargetRunner)),
	storedValues("code_scans", "status", wirespec.GoEnumValues(api.CodeScanStatusPending, api.CodeScanStatusRunning, api.CodeScanStatusComplete, api.CodeScanStatusFailed, api.CodeScanStatusTimedOut, api.CodeScanStatusCanceled, api.CodeScanStatusSuperseded)),
	// The ledger stores only recorded states; not_observed, unverified and
	// ignored are derived from absence facts at read time.
	storedValues("scan_finding_ledger", "state", wirespec.GoEnumValues(api.FindingLedgerOpen, api.FindingLedgerReopened, api.FindingLedgerFixed)),
}

// Each enum column's CHECK lists exactly the Go values it stores.
func enumColumnsMatchGo(r *invariants.Run) {
	for _, c := range enumColumns {
		values, ok := checkValues(r, tableSQL(r, c.table), c.column)
		if !ok {
			r.ReportInput(schemaObject(r, "TABLE", c.table, c.table+"."+c.column), "%s.%s has no CHECK listing its values", c.table, c.column)
			continue
		}
		r.Agree(snib.Side{Name: "stored Go values", Items: c.items}, snib.Side{Name: c.table + "." + c.column, Items: values})
	}
}

// checkValues returns the values a CHECK (column IN (…)) admits.
func checkValues(r *invariants.Run, sql, column string) ([]snib.Item, bool) {
	source := r.Text(invariants.SchemaPath)
	for _, clause := range checkClauses(sql) {
		m := regexp.MustCompile(`(?is)\b` + regexp.QuoteMeta(column) + `\s+IN\s*\(([^)]*)\)`).FindStringSubmatchIndex(clause)
		if m == nil {
			continue
		}
		// SQLite normalizes CREATE TABLE's prefix but keeps the definition.
		body := sql[strings.IndexByte(sql, '('):]
		if strings.Count(source, body) != 1 || strings.Count(body, clause) != 1 {
			r.Fatalf("cannot locate the CHECK for %s uniquely in schema.sql", column)
		}
		offset := strings.Index(source, body) + strings.Index(body, clause) + m[2]
		var out []snib.Item
		for _, raw := range strings.Split(clause[m[2]:m[3]], ",") {
			if value := strings.Trim(strings.TrimSpace(raw), "'"); value != "" {
				at := offset + strings.Index(raw, value)
				out = append(out, snib.InputItem(invariants.TextSite(invariants.SchemaPath, source, at, value)))
			}
			offset += len(raw) + 1
		}
		return out, true
	}
	return nil, false
}

// Every table declares its lifetime: owned through a cascading foreign key
// to its owner, or a reasoned class with no owner.
func everyTableDeclaresItsLifetime(r *invariants.Run) {
	parents := cascadeParents(r)
	lifetimes := tableLifetimes
	for _, table := range sortedKeys(parents) {
		lifetime, ok := lifetimes[table]
		if !ok {
			r.ReportInput(schemaObject(r, "TABLE", table, table), "%s has no entry in tableLifetimes", table)
			continue
		}
		switch lifetime.Class {
		case lifetimeCascadeOwned:
			if !parents[table][lifetime.Owner] {
				r.ReportInput(schemaObject(r, "TABLE", table, table), "%s has no ON DELETE CASCADE foreign key to its owner %s", table, lifetime.Owner)
			}
		case lifetimeForever, lifetimeReceiptWithRetention, lifetimeProjection, lifetimeCache:
			if lifetime.Reason == "" || lifetime.Owner != "" {
				r.ReportInput(schemaObject(r, "TABLE", table, table), "%s: %s needs a reason and no owner", table, lifetime.Class)
			}
		default:
			r.ReportInput(schemaObject(r, "TABLE", table, table), "%s: unknown lifetime class %s", table, lifetime.Class)
		}
	}
	for _, table := range sortedKeys(lifetimes) {
		if _, ok := parents[table]; !ok {
			r.Report("%s is in tableLifetimes but not in the schema", table)
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
