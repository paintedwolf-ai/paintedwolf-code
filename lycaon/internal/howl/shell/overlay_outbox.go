package shell

import (
	"context"
	"fmt"
	"strings"
)

// OverlayOutboxPart bounds one outbox row. A program may write more file
// bytes than one database value can hold, so an entry spans as many rows as
// it needs, all committed with the database change.
const OverlayOutboxPart = 8 << 20

func (s *workspaceStore) writeOverlayOutbox(ctx context.Context, e OverlayOutboxEntry) error {
	if err := s.deleteOverlayOutbox(ctx, e.ID); err != nil {
		return err
	}
	for part, rest := 0, e.Payload; part == 0 || len(rest) > 0; part++ {
		id, n := e.ID, min(len(rest), OverlayOutboxPart)
		if part > 0 {
			id = fmt.Sprintf("%s#%d", e.ID, part)
		}
		if _, err := s.c.ExecContext(ctx, "INSERT INTO main.howl_outbox VALUES(?,?)", id, string(rest[:n])); err != nil {
			return err
		}
		rest = rest[n:]
	}
	return nil
}

func (s *workspaceStore) deleteOverlayOutbox(ctx context.Context, id string) error {
	_, err := s.c.ExecContext(ctx, "DELETE FROM main.howl_outbox WHERE id=?1 OR substr(id,1,length(?1)+1)=?1||'#'", id)
	return err
}

// ReadOverlayOutbox returns pending file-overlay outbox entries persisted in
// main.howl_outbox.
func ReadOverlayOutbox(ctx context.Context, in Invocation) ([]OverlayOutboxEntry, error) {
	var out []OverlayOutboxEntry
	_, err := runTransfer(ctx, in, func(ctx context.Context, s *session) error {
		rows, err := s.store.c.QueryContext(ctx, "SELECT id, payload FROM main.howl_outbox WHERE id LIKE 'overlay:%' ORDER BY rowid")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var e OverlayOutboxEntry
			var payload string
			if err := rows.Scan(&e.ID, &payload); err != nil {
				return err
			}
			if n := len(out); n > 0 && strings.HasPrefix(e.ID, out[n-1].ID+"#") {
				out[n-1].Payload = append(out[n-1].Payload, payload...)
				continue
			}
			e.Payload = []byte(payload)
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// DeleteOverlayOutbox removes a settled file-overlay outbox entry from
// main.howl_outbox.
func DeleteOverlayOutbox(ctx context.Context, in Invocation, id string) error {
	if !strings.HasPrefix(id, OverlayOutboxPrefix) {
		return fail(Admission, "invalid overlay outbox identity")
	}
	_, err := runTransfer(ctx, in, func(ctx context.Context, s *session) error {
		if err := s.store.acquireWriter(ctx); err != nil {
			return err
		}
		defer s.store.releaseWriter()
		return s.store.in.Broker.Guard(ctx, []string{s.store.leases["main"].RootID}, func() error {
			return s.store.deleteOverlayOutbox(ctx, id)
		})
	})
	return err
}
