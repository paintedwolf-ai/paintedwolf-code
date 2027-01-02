package sqlschema

import (
	"go/ast"
	"go/token"
	"regexp"
	"slices"
	"strings"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/outbox"
)

var schema = invariants.File(invariants.SchemaPath)

var schemaRules = []invariants.Invariant{
	{Name: "session-delete-has-one-write-path", Claim: "Session deletion statements live in the one deletion implementation.", Anchors: []invariants.Anchor{invariants.Func("internal/db", "DeleteSessionTreeOnly")}, Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/db/session_delete.go:DeleteSessionTreeOnly", Reason: "owns the transaction that deletes a session and records reclamation"},
	}, Check: sessionDeleteHasOneWritePath},
	{Name: "no-trigger-writes-the-event-outbox", Claim: "Only explicit writers populate the event outbox.", Anchors: []invariants.Anchor{schema}, Check: noTriggerWritesTheOutbox},
	{Name: "event-tables-have-no-inserting-triggers", Claim: "Event tables have no triggers that insert rows.", Anchors: []invariants.Anchor{schema}, Check: eventTablesHaveNoInsertingTriggers},
	{Name: "record-stamps-are-never-domain-time", Claim: "Domain chronology comes from event timestamps rather than record or file update stamps.", Anchors: []invariants.Anchor{schema}, Exempt: stampAgedCaches, Check: recordStampsAreNeverDomainTime},
	{Name: "no-inline-ddl-in-internal-db", Claim: "Schema definitions live in migrations and schema files outside Go code.", Anchors: []invariants.Anchor{schema}, Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/db/migrations/authority_kinds.go", Reason: "a registered migration step that rebuilds chat_grants with re-encoded authority rows"},
		{Call: "check", Finding: "violation", Key: "internal/db/migrations/recovery_format.go", Reason: "a registered migration step that renames checkpoint_decision_stamps_new after retiring released columns"},
		{Call: "check", Finding: "violation", Key: "internal/db/migrations/retire.go", Reason: "a registered migration step; migrations are where a released schema changes"},
	}, Check: noInlineDDLInInternalDB},
	{Name: "person-columns-are-keyed-constrained-and-indexed", Claim: "Person columns have foreign keys and leading indexes and constrain nullable references.", Anchors: []invariants.Anchor{schema}, Check: personColumnsAreKeyedConstrainedAndIndexed},
	{Name: "person-actor-vocabulary-names-the-person", Claim: "Actor values that designate a person have a corresponding person reference.", Anchors: []invariants.Anchor{schema}, Exempt: derivedPersonTables, Check: personActorVocabularyNamesThePerson},
	{Name: "every-table-declares-its-lifetime", Claim: "Each table declares its lifetime and a cascading reference to its owner when required.", Anchors: []invariants.Anchor{schema}, Check: everyTableDeclaresItsLifetime},
	{Name: "enum-columns-match-go", Claim: "Each schema value list marked with a Go vocabulary admits exactly the constants that type declares.", Anchors: []invariants.Anchor{schema}, Check: enumColumnsMatchGo},
	{Name: "vocabulary-lists-have-declared-sources", Claim: "A literal value list in SQL is rendered from its declared vocabulary, so a new value reaches every constraint and query.", Anchors: []invariants.Anchor{schema}, Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/recordrelations/released_wait.go:waitForCondition:state", Reason: "text of a query that is shown to an agent and that the host does not run"},
	}, Check: vocabularyListsHaveDeclaredSources},
	{Name: "undecided-overlays-use-the-view", Claim: "SQL queries ask undecided_worker_overlays rather than filtering worker_jobs by merge_status = 'pending' directly.", Anchors: []invariants.Anchor{schema}, Check: undecidedOverlaysUseTheView},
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
			if inComment(f.Syntax(), pos) {
				continue
			}
			r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(pos)}, "deletes sessions outside db.DeleteSessionTreeOnly")
		}
	}
	for _, f := range r.Tree("lycaon/internal", ".sql") {
		for _, match := range statements.FindAllStringIndex(f.Text(), -1) {
			file := "lycaon/internal/" + f.Rel
			r.ReportInput(invariants.TextSite(file, f.Text(), match[0], file), invariants.ID{Call: "check", Finding: "violation", Key: file}, "deletes sessions outside db.DeleteSessionTreeOnly")
		}
	}
}

func inComment(file *ast.File, pos token.Pos) bool {
	return slices.ContainsFunc(file.Comments, func(group *ast.CommentGroup) bool {
		return group.Pos() <= pos && pos < group.End()
	})
}

// Events for durable entities are enqueued in Go, inside the transaction
// that makes the mutation durable, never from a trigger.
func noTriggerWritesTheOutbox(r *invariants.Run) {
	for _, trigger := range outbox.Triggers(r) {
		if strings.Contains(strings.ToLower(trigger.SQL), "event_outbox") {
			r.ReportInput(schemaObject(r, "TRIGGER", trigger.Name, trigger.Name), invariants.ID{Call: "check", Finding: "violation", Key: schemaObject(r, "TRIGGER", trigger.Name, trigger.Name).Key}, "trigger %s writes event_outbox", trigger.Name)
		}
	}
}

// housekeepingTables maintain internal storage beside an announced write.
var housekeepingTables = map[string]bool{
	"content_blob_reclaim_queue":     true,
	"source_blob_reclaim_queue":      true,
	"artifact_gc_queue":              true,
	"released_files":                 true, // names files for the clean-up, which alone reads it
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
				r.ReportInput(schemaObject(r, "TRIGGER", trigger.Name, trigger.Name), invariants.ID{Call: "check", Finding: "violation", Key: schemaObject(r, "TRIGGER", trigger.Name, trigger.Name).Key}, "trigger %s on event table %s inserts into %s", trigger.Name, trigger.Table, into)
			}
		}
	}
}

// stampAgedCaches are rebuildable caches that may order or age their own
// entries by a record stamp, keyed by internal directory, and the file whose
// mtime check shows a file was written after its record.
var stampAgedCaches = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: "internal/blobstore", Reason: "reclaims unreferenced blobs past a grace period"},
	{Call: "check", Finding: "violation", Key: "internal/debugretention", Reason: "prunes debug captures by age"},
	{Call: "check", Finding: "violation", Key: "internal/sourceblob", Reason: "reclaims unreferenced blobs past a grace period"},
	{Call: "check", Finding: "violation", Key: "internal/sourcecatalog", Reason: "retires unused index generations"},
	{Call: "check", Finding: "violation", Key: "internal/webindex", Reason: "evicts the least recently refreshed cached pages"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/working_resume.go", Reason: "a view's backing file written after its last working-log record; it orders nothing"},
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
			if m := pattern.FindStringIndex(text); m != nil {
				r.ReportInput(invariants.TextSite("lycaon/"+rel, text, m[0], stampSite(rel)), invariants.ID{Call: "check", Finding: "violation", Key: stampSite(rel)}, "uses a record stamp as domain time: %s", text[m[0]:m[1]])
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

// stampSite uses the cache directory for a directory-wide permission.
func stampSite(rel string) string {
	for _, cache := range stampAgedCaches {
		if strings.HasPrefix(rel, cache.Key+"/") {
			return cache.Key
		}
	}
	return rel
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
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "contains %q, edit schema.sql instead", ddl)
					break
				}
			}
			return true
		})
	}
}

// Every table declares its lifetime: owned through a cascading foreign key
// to its owner, or a reasoned class with no owner.
func everyTableDeclaresItsLifetime(r *invariants.Run) {
	parents := cascadeParents(r)
	lifetimes := tableLifetimes
	for _, table := range sortedKeys(parents) {
		lifetime, ok := lifetimes[table]
		if !ok {
			r.ReportInput(schemaObject(r, "TABLE", table, table), invariants.ID{Call: "check", Finding: "violation", Key: schemaObject(r, "TABLE", table, table).Key}, "%s has no entry in tableLifetimes", table)
			continue
		}
		switch lifetime.Class {
		case lifetimeCascadeOwned:
			if !parents[table][lifetime.Owner] {
				r.ReportInput(schemaObject(r, "TABLE", table, table), invariants.ID{Call: "check", Finding: "violation", Key: schemaObject(r, "TABLE", table, table).Key}, "%s has no ON DELETE CASCADE foreign key to its owner %s", table, lifetime.Owner)
			}
		case lifetimeForever, lifetimeReceiptWithRetention, lifetimeProjection, lifetimeCache:
			if lifetime.Reason == "" || lifetime.Owner != "" {
				r.ReportInput(schemaObject(r, "TABLE", table, table), invariants.ID{Call: "check", Finding: "violation", Key: schemaObject(r, "TABLE", table, table).Key}, "%s: %s needs a reason and no owner", table, lifetime.Class)
			}
		default:
			r.ReportInput(schemaObject(r, "TABLE", table, table), invariants.ID{Call: "check", Finding: "violation", Key: schemaObject(r, "TABLE", table, table).Key}, "%s: unknown lifetime class %s", table, lifetime.Class)
		}
	}
	for _, table := range sortedKeys(lifetimes) {
		if _, ok := parents[table]; !ok {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s is in tableLifetimes but not in the schema", table)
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

var pendingMergeStatusPredicate = regexp.MustCompile(`(?i)\b(?:WHERE|AND|OR)\s+(?:[a-z_][a-z0-9_]*\.)?merge_status\s*=\s*'pending'`)

// Queries that ask whether a worker job has an undecided overlay must read
// undecided_worker_overlays so ended, write-scope, folder, and pending checks
// stay in one place.
func undecidedOverlaysUseTheView(r *invariants.Run) {
	for _, f := range r.Tree("lycaon/internal", ".sql") {
		if f.Rel == "db/schema.sql" || f.Rel == "db/migrations/undecided_worker_overlays.sql" {
			continue
		}
		for _, match := range pendingMergeStatusPredicate.FindAllStringIndex(f.Text(), -1) {
			file := "lycaon/internal/" + f.Rel
			r.ReportInput(invariants.TextSite(file, f.Text(), match[0], file), invariants.ID{Call: "check", Finding: "violation", Key: file}, "filters worker_jobs by merge_status = 'pending' outside undecided_worker_overlays")
		}
	}
}
