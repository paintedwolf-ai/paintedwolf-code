package readiness

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/preflight"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// Recovery reports what startup recovery left, by the names the app shows.
type Recovery struct {
	registry *bootrecovery.Registry
	database db.DBTX
}

func NewRecovery(registry *bootrecovery.Registry, database db.DBTX) *Recovery {
	return &Recovery{registry: registry, database: database}
}

// Unsettled names each item once, however many recoveries left it.
func (r *Recovery) Unsettled(ctx context.Context) preflight.Unsettled {
	type key struct {
		kind bootrecovery.ItemKind
		id   string
	}
	var left preflight.Unsettled
	named := make(map[key]struct{})
	for _, outcome := range r.registry.Unsettled() {
		for _, item := range outcome.Items {
			k := key{item.Kind, item.ID}
			if _, again := named[k]; again {
				continue
			}
			named[k] = struct{}{}
			left.Items = append(left.Items, preflight.UnsettledItem{ID: string(item.Kind) + " " + item.ID, Name: r.name(ctx, item)})
		}
		if outcome.Degraded() || outcome.Skipped() {
			left.Recoveries = append(left.Recoveries, strings.ReplaceAll(outcome.Name, "-", " "))
		}
	}
	return left
}

// name uses the item's own name and the chat or project it belongs to, else its day, else its id.
func (r *Recovery) name(ctx context.Context, item *bootrecovery.ItemError) string {
	source := itemNames[item.Kind]
	if source.word == "" {
		source.word = strings.ReplaceAll(string(item.Kind), "_", " ")
	}
	var own, place, created string
	if source.query != "" {
		// An item that cannot be read here keeps its id.
		_ = r.database.QueryRowContext(ctx, source.query, item.ID).Scan(&own, &place, &created)
	}
	name := source.word
	if own != "" {
		name += ` "` + own + `"`
	}
	if place != "" {
		name += " in " + source.place + ` "` + place + `"`
	}
	if own != "" || place != "" {
		return name
	}
	if at, err := time.Parse(timelayout.Layout, created); err == nil {
		return name + " from " + at.Local().Format("2 January 2006")
	}
	return name + " " + item.ID
}

// itemNames holds the word for each kind, the kind of place it belongs to, and a query for its own
// name, the name of its place and its time.
var itemNames = map[bootrecovery.ItemKind]struct{ word, place, query string }{
	bootrecovery.ItemChat: {"chat", "", `SELECT COALESCE(title, ''), '', created_at FROM sessions WHERE id = ?`},
	bootrecovery.ItemApproval: {"approval", "chat", `SELECT c.title, COALESCE(s.title, ''), c.created_at
		FROM checkpoints c JOIN sessions s ON s.id = c.session_id WHERE c.id = ?`},
	bootrecovery.ItemChatPermission: {"permission", "chat", `SELECT '', COALESCE(s.title, ''), g.created_at
		FROM chat_grants g JOIN sessions s ON s.id = g.chat_session_id WHERE g.id = ?`},
	bootrecovery.ItemPrompt: {"message", "chat", `SELECT '', COALESCE(s.title, ''), p.created_at
		FROM prompt_submissions p JOIN sessions s ON s.id = p.session_id WHERE p.id = ?`},
	bootrecovery.ItemRewind: {"rewind", "chat", `SELECT '', COALESCE(s.title, ''), r.created_at
		FROM rewind_operations r JOIN sessions s ON s.id = r.session_id WHERE r.id = ?`},
	bootrecovery.ItemWait: {"wait", "chat", `SELECT '', COALESCE(s.title, ''), w.created_at
		FROM wait_leases w JOIN sessions s ON s.id = w.session_id WHERE w.id = ?`},
	bootrecovery.ItemWatch: {"watch", "chat", `SELECT COALESCE(n.name, ''), COALESCE(s.title, ''), w.created_at
		FROM watch_registrations w LEFT JOIN standing_watch_settings n ON n.watch_id = w.watch_id
		LEFT JOIN sessions s ON s.id = w.session_id WHERE w.watch_id = ?`},
	bootrecovery.ItemWorkflow: {"workflow", "chat", `SELECT '', COALESCE(s.title, ''), w.created_at
		FROM workflow_runs w JOIN sessions s ON s.id = w.session_id WHERE w.id = ?`},
	bootrecovery.ItemWorker: {"worker", "chat", `SELECT COALESCE(c.title, ''), COALESCE(s.title, ''), w.created_at
		FROM worker_jobs w LEFT JOIN sessions c ON c.id = w.child_session_id
		LEFT JOIN sessions s ON s.id = w.parent_session_id WHERE w.id = ?`},
	bootrecovery.ItemProject: {"project", "", `SELECT COALESCE(name, ''), '', created_at FROM projects WHERE id = ?`},
	bootrecovery.ItemHomeStart: {"new chat", "project", `SELECT '', COALESCE(p.name, ''), h.created_at
		FROM home_starts h LEFT JOIN projects p ON p.id = h.project_id WHERE h.launch_id = ?`},
	bootrecovery.ItemDocument: {"document", "project", `SELECT d.path, COALESCE(p.name, ''), d.created_at
		FROM editor_documents d JOIN projects p ON p.id = d.project_id WHERE d.id = ?`},
	bootrecovery.ItemExtension: {"extension change", "project", `SELECT '', COALESCE(p.name, ''), e.created_at
		FROM extension_operations e LEFT JOIN projects p ON p.id = e.project_id WHERE e.id = ?`},
	bootrecovery.ItemFileChange: {"file change", "project", `SELECT '', COALESCE(p.name, ''), c.created_at FROM (
			SELECT id, project_id, created_at FROM source_mutations
			UNION ALL SELECT id, project_id, created_at FROM source_file_requests
			UNION ALL SELECT id, project_id, created_at FROM editor_retargets
		) c JOIN projects p ON p.id = c.project_id WHERE c.id = ?`},
}
