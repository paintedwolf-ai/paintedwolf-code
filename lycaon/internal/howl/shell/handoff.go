package shell

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

// Handoff is a host-reviewed, create-only transfer between actor views.
// Projection maps opaque source keys to keys for the same attachments in the
// destination scope. The destination broker guards BOTH frames at commit.
type Handoff struct {
	Assignment, SourceRoot, DestinationRoot, Table, As string
	SourceGeneration, DestinationGeneration            int64
	Projection                                         map[string]string
}

// CopyInvestigation streams one authorized table and its indexes under a
// source read lock. Neither a workspace image nor private receipts are copied.
func CopyInvestigation(ctx context.Context, from, to Invocation, h Handoff) (out Result, err error) {
	out.Status = 1
	if len(from.Args) != 1 || h.Assignment == "" || h.SourceRoot == "" || h.DestinationRoot == "" || h.SourceRoot == h.DestinationRoot || h.Projection[h.SourceRoot] != h.DestinationRoot || h.Table == "" {
		return out, fail(Admission, "invalid handoff")
	}
	h.Projection = maps.Clone(h.Projection)
	source, err := openWorkspace(ctx, from, from.Args[0], true)
	if err != nil {
		return out, err
	}
	defer func() {
		if e := source.close(ctx); e != nil {
			out.Status = 1
			err = errors.Join(err, e)
		}
	}()
	if source.leases["main"].RootID != h.SourceRoot || source.policy.Reserved(h.Table) {
		return out, fail(UnknownObject, "unavailable input")
	}
	err = sqlconn.Meter(ctx, source.c, sqlconn.StorageDeadline, func(ctx context.Context) error {
		if _, e := source.c.ExecContext(ctx, "BEGIN"); e != nil {
			return e
		}
		if e := source.pin(ctx); e != nil {
			return e
		}
		if h.SourceGeneration != source.generations["main"] {
			return fail(Stale, "input generation changed")
		}
		deps, e := source.objects(ctx, "main", h.Table)
		if e != nil {
			return e
		}
		if e := source.authorize(ctx, deps); e != nil {
			return e
		}
		var name string
		if e := source.c.QueryRowContext(ctx, "SELECT name FROM main.howl_objects WHERE name=? AND kind='table'", h.Table).Scan(&name); e != nil {
			return fail(UnknownObject, "unknown input")
		}
		target := h.As
		if target == "" {
			target = name
		}
		if source.policy.Reserved(target) || strings.ContainsRune(target, 0) || len(target) > 1024 {
			return fail(Admission, "invalid destination")
		}
		projected := proof{}
		for _, src := range deps {
			id := h.Projection[src.Root]
			if id == "" {
				return fail(UnknownObject, "inaccessible lineage")
			}
			src.Root = id
			projected.add(src)
		}
		body, e := json.Marshal(h)
		if e != nil {
			return e
		}
		stamp := fmt.Sprintf("%x", sha256.Sum256(body))
		projected.add(Source{Root: h.DestinationRoot, Relation: "handoff", Snapshot: stamp, Digest: stamp})
		// Prepare rename while the source owns the only open connection. The
		// independent schema image is retired before admission of the writer.
		var renamed []declaration
		if target != name {
			renamed, e = source.renamedLayout(ctx, name, target, stamp)
			if e != nil {
				return e
			}
		}
		out, e = runTransfer(ctx, to, func(ctx context.Context, dest *session) error {
			if dest.leases["main"].RootID != h.DestinationRoot {
				return fail(Admission, "wrong destination")
			}
			if e := dest.checkDelivery(ctx); e != nil {
				return e
			}
			if dest.generations["main"] != h.DestinationGeneration {
				return fail(Stale, "destination changed")
			}
			if e := dest.authorize(ctx, projected); e != nil {
				return e
			}
			var collision bool
			if e := dest.c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name=? COLLATE NOCASE)", target).Scan(&collision); e != nil {
				return e
			}
			if collision {
				return fail(Stale, "destination occupied")
			}
			operation := &admit.Plan{SQL: "HANDOFF " + quote(target) + " " + stamp, Writes: map[admit.Object]bool{{DB: "main", Name: admit.Fold(target)}: true}}
			if _, e := dest.beginWrite(ctx, operation, projected); e != nil {
				return e
			}
			if target != name {
				plan, e := createTable(ctx, dest.c, target, dest.policy, renamed)
				if e == nil {
					e = copyValues(ctx, source.c, dest.c, name, target)
				}
				if e != nil {
					return e
				}
				if e := dest.recordTransfer(ctx, plan, projected); e != nil {
					return e
				}
			} else if e := dest.restoreImage(ctx, source.c, imageManifest{Table: name}, projected); e != nil {
				return e
			}
			return dest.finish(ctx, "COMMIT")
		})
		return e
	})
	if err != nil {
		out.Status = 1
	}
	return out, err
}
