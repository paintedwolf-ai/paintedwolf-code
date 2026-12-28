package sqlschema

import (
	"go/ast"
	"go/token"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/outbox"
)

var schema = invariants.File(invariants.SchemaPath)

var schemaRules = []invariants.Invariant{
	{Name: "session-delete-has-one-write-path", Claim: "Session deletion spans rows without shared foreign keys, so one function writes it: db.DeleteSessionTree.", Anchors: []invariants.Anchor{invariants.Func("internal/db", "DeleteSessionTreeOnly")}, Check: sessionDeleteHasOneWritePath},
	{Name: "no-trigger-writes-the-event-outbox", Claim: "Events for durable entities are enqueued in Go, inside the transaction that makes the mutation durable, never from a trigger.", Anchors: []invariants.Anchor{schema}, Check: noTriggerWritesTheOutbox},
	{Name: "event-tables-have-no-inserting-triggers", Claim: "A trigger on an event table may maintain search indexes and reclamation queues, never insert rows of its own.", Anchors: []invariants.Anchor{schema}, Check: eventTablesHaveNoInsertingTriggers},
	{Name: "record-stamps-are-never-domain-time", Claim: "A record stamp (updated_at, a file mtime) is never domain time.", Anchors: []invariants.Anchor{schema}, Exempt: stampAgedCaches, Check: recordStampsAreNeverDomainTime},
	{Name: "no-inline-ddl-in-internal-db",
		Claim: "The schema lives in schema.sql and migrations, never in internal/db Go.", Anchors: []invariants.Anchor{schema}, Exempt: []invariants.Exemption{
			{Call: "check", Finding: "violation", Key: "internal/db/migrations/recovery_format.go", Reason: "registered conversion of two frozen prerelease table layouts into the current schema"},
			{Call: "check", Finding: "violation", Key: "internal/db/migrations/authority_kinds.go", Reason: "a registered migration step that rebuilds chat_grants with re-encoded authority rows"},
			{Call: "check", Finding: "violation", Key: "internal/db/migrations/retire.go", Reason: "a registered migration step; migrations are where a released schema changes"},
		}, Check: noInlineDDLInInternalDB},
	{Name: "person-columns-are-keyed-constrained-and-indexed", Claim: "A people(id) column is constrained when nullable and leads an index, and every *person_id column references people(id).", Anchors: []invariants.Anchor{schema}, Check: personColumnsAreKeyedConstrainedAndIndexed},
	{Name: "person-actor-vocabulary-names-the-person", Claim: "A row whose actor vocabulary names a person records which person.", Anchors: []invariants.Anchor{schema}, Exempt: derivedPersonTables, Check: personActorVocabularyNamesThePerson},
	{Name: "every-table-declares-its-lifetime", Claim: "Every table declares its lifetime: owned through a cascading foreign key to its owner, or a reasoned class with no owner.", Anchors: []invariants.Anchor{schema}, Check: everyTableDeclaresItsLifetime},
	{Name: "enum-columns-match-go", Claim: "Each schema value list marked with a Go vocabulary admits exactly the constants that type declares.", Anchors: []invariants.Anchor{schema}, Check: enumColumnsMatchGo},
	{Name: "vocabulary-lists-have-declared-sources", Claim: "Check literal IN lists in SQL and Go source. Frozen migrations retain their original lists and the empty string denotes an unset column.", Anchors: []invariants.Anchor{schema}, Check: vocabularyListsHaveDeclaredSources},
}

// Session deletion spans rows without shared foreign keys, so one function
// writes it: db.DeleteSessionTree.
func sessionDeleteHasOneWritePath(r *invariants.Run) {
	const door = "lycaon/internal/db/session_delete.go"
	statements := []*regexp.Regexp{
		regexp.MustCompile(`(?i)DELETE\s+FROM\s+sessions\s+WHERE`),
		regexp.MustCompile(`(?i)DELETE\s+FROM\s+evidence_index\s+WHERE\s+session_id\s*=`),
	}
	var sources []struct{ rel, text string }
	for _, f := range r.GoFiles(invariants.Production, "internal", "pkg") {
		sources = append(sources, struct{ rel, text string }{"lycaon/" + f.Rel, string(f.Bytes())})
	}
	for _, f := range r.Tree("lycaon/internal", ".sql") {
		sources = append(sources, struct{ rel, text string }{"lycaon/internal/" + f.Rel, f.Text()})
	}
	found := false
	for _, src := range sources {
		for _, re := range statements {
			if !re.MatchString(src.text) {
				continue
			}
			if src.rel == door {
				found = true
				continue
			}
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s deletes sessions outside db.DeleteSessionTree: %s", src.rel, re)
		}
	}
	if !found {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s holds no session delete statement", door)
	}
}

// Events for durable entities are enqueued in Go, inside the transaction
// that makes the mutation durable, never from a trigger.
func noTriggerWritesTheOutbox(r *invariants.Run) {
	for _, trigger := range outbox.Triggers(r) {
		if strings.Contains(strings.ToLower(trigger.SQL), "event_outbox") {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "trigger %s writes event_outbox", trigger.Name)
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
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "trigger %s on event table %s inserts into %s", trigger.Name, trigger.Table, into)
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
			if match := pattern.FindString(text); match != "" && !exemptCache(r, rel) {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "lycaon/%s: %s", rel, match)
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
	return len(parts) > 1 && r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: parts[0] + "/" + parts[1]}) || r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: rel})
}

// The schema lives in schema.sql and migrations, never in internal/db Go.
func noInlineDDLInInternalDB(r *invariants.Run) {
	for _, f := range r.GoFiles(func(f *invariants.GoFile) bool {
		base := f.Rel[strings.LastIndexByte(f.Rel, '/')+1:]
		return !f.IsTest && !strings.HasSuffix(base, ".sql.go") && base != "models.go"
	}, "internal/db") {
		if r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}) {
			continue
		}
		ast.Inspect(f.Syntax(), func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			for _, ddl := range []string{"ALTER TABLE", "CREATE TABLE", "CREATE INDEX", "DROP COLUMN"} {
				if strings.Contains(lit.Value, ddl) {
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(lit.Pos())}, "contains %q; edit schema.sql instead", ddl)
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
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s has no entry in tableLifetimes", table)
			continue
		}
		switch lifetime.Class {
		case lifetimeCascadeOwned:
			if !parents[table][lifetime.Owner] {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s has no ON DELETE CASCADE foreign key to its owner %s", table, lifetime.Owner)
			}
		case lifetimeForever, lifetimeReceiptWithRetention, lifetimeProjection, lifetimeCache:
			if lifetime.Reason == "" || lifetime.Owner != "" {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: %s needs a reason and no owner", table, lifetime.Class)
			}
		default:
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: unknown lifetime class %s", table, lifetime.Class)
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
