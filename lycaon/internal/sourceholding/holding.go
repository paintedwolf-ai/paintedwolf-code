// Package sourceholding declares who keeps a stored source object, and for
// what. An object without a holder is reclaimed.
package sourceholding

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// Purpose is what a holder keeps an object for.
type Purpose string

const (
	// History shows an object's bytes to people and agents. Every other
	// purpose gives them back only to the recovery that kept them.
	History Purpose = "history"
	// WorkerStart rebuilds the files a worker began with.
	WorkerStart Purpose = "worker_start"
	// CommandStart answers for a file until the command's window settles.
	CommandStart Purpose = "command_start"
	// Checkpoint rewinds a chat's files.
	Checkpoint Purpose = "checkpoint"
	// Deletion brings back what the app moved or removed.
	Deletion Purpose = "deletion"
	// Snapshot names a file's content; the bytes can be read again.
	Snapshot Purpose = "snapshot"
)

// holding is a table whose rows hold objects for one purpose.
type holding struct {
	purpose                     Purpose
	table, object, holder, kept string
}

var holdings = []holding{
	{purpose: History, table: "source_versions", object: "content_sha256", holder: "id", kept: "capture_state = 'stored' AND content_sha256 != ''"},
	{purpose: WorkerStart, table: "worker_baseline_objects", object: "sha256", holder: "baseline_id"},
	{purpose: CommandStart, table: "source_command_window_objects", object: "sha256", holder: "window_id"},
	{purpose: Checkpoint, table: "checkpoint_object_refs", object: "sha256", holder: "session_id || ':' || anchor_id"},
	{purpose: Deletion, table: "source_recovery_objects", object: "sha256", holder: "recovery_id"},
	{purpose: Snapshot, table: "source_manifest_entries", object: "sha256", holder: "chunk_id", kept: "sha256 != ''"},
}

func (h holding) where(terms ...string) string {
	if h.kept != "" {
		terms = append(terms, h.kept)
	}
	if len(terms) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(terms, " AND ")
}

// Held is the SQL condition that anyone keeps the object an outer row names.
// One probe for each table lets SQLite search its index.
func Held(object string) string { return heldExcept(object, "", "") }

// HeldByOthers is Held without the holders of one purpose that match, a SQL
// comparison such as "= v.id".
func HeldByOthers(object string, purpose Purpose, match string) string {
	return heldExcept(object, purpose, match)
}

func heldExcept(object string, purpose Purpose, match string) string {
	probes := make([]string, 0, len(holdings))
	for _, h := range holdings {
		terms := []string{h.table + "." + h.object + " = " + object}
		if h.purpose == purpose {
			terms = append(terms, "NOT (("+h.holder+") "+match+")")
		}
		probes = append(probes, "EXISTS(SELECT 1 FROM "+h.table+h.where(terms...)+")")
	}
	return "(" + strings.Join(probes, " OR ") + ")"
}

// HeldBy selects the objects that matching holders of one purpose keep.
func HeldBy(purpose Purpose, match string) string {
	for _, h := range holdings {
		if h.purpose == purpose {
			return "SELECT " + h.object + " FROM " + h.table + h.where("("+h.holder+") "+match)
		}
	}
	panic(fmt.Sprintf("no holder keeps source objects for %q", purpose))
}

// Irreplaceable selects every object whose bytes a copy of the store needs.
// A file that only a snapshot names is read again.
func Irreplaceable() string {
	var selects []string
	for _, h := range holdings {
		if h.purpose != Snapshot {
			selects = append(selects, "SELECT "+h.object+" AS sha256 FROM "+h.table+h.where())
		}
	}
	return strings.Join(selects, " UNION ")
}

// Candidate is an object that lost a holder or never had one.
type Candidate struct {
	Object db.SourceBlobObjects
	Held   bool
}

var reclaimCandidates = `SELECT object.sha256, object.size, object.stored_size, object.storage_relpath, ` + Held("object.sha256") + `
FROM source_blob_reclaim_queue queue
JOIN source_blob_objects object ON object.sha256 = queue.sha256
ORDER BY queue.sha256
LIMIT ?`

// ReclaimCandidates reads the next queued objects and whether each is held.
func ReclaimCandidates(ctx context.Context, database db.DBTX, limit int) ([]Candidate, error) {
	rows, err := database.QueryContext(ctx, reclaimCandidates, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Candidate
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.Object.Sha256, &c.Object.Size, &c.Object.StoredSize, &c.Object.StorageRelpath, &c.Held); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
