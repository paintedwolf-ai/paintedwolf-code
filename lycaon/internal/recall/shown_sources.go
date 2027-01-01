package recall

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/pkg/api"
)

// shownMessage is a message of the transcript and what an answer shows of it.
type shownMessage struct {
	sessionID, messageID string
	text                 strings.Builder
}

// SourcesShown returns the source locations of the messages that shown rows
// come from, as far as the rows mention them or read from them. A record keeps
// the location it was observed at, and the text alone never adds one.
func (s *Service) SourcesShown(ctx context.Context, caller RelationCaller, rows []evidence.ShownRecord) (*api.SourceContext, error) {
	r := relationReader{db: s.db, dataDir: s.dataDir, caller: caller, work: &statementWork{}, router: s.router}
	messages, err := r.messagesShown(ctx, rows)
	if err != nil {
		return nil, err
	}
	contexts := make([]*api.SourceContext, 0, len(messages))
	for _, m := range messages {
		recorded, err := sourceref.ReadContext(ctx, s.db, m.sessionID, m.messageID)
		if err != nil {
			return nil, err
		}
		if recorded == nil {
			continue
		}
		if err := r.keepVisible(ctx, recorded); err != nil {
			return nil, err
		}
		contexts = append(contexts, sourceref.Mentioned(recorded, m.text.String()))
	}
	return sourceref.Merge(contexts...), nil
}

// messagesShown groups the rows by the message that holds them, in their order.
func (r relationReader) messagesShown(ctx context.Context, rows []evidence.ShownRecord) ([]*shownMessage, error) {
	var out []*shownMessage
	known := map[string]*shownMessage{}
	for _, row := range rows {
		name := recordrelations.Name(row.Relation)
		if len(row.Identity) == 0 {
			continue
		}
		key := "message\x00" + row.Identity[0]
		if name == recordrelations.ObservationLines {
			key = strings.Join(row.Identity[:min(2, len(row.Identity))], "\x00")
		}
		m, seen := known[key]
		if !seen {
			var err error
			switch name {
			case recordrelations.ObservationLines:
				m, err = r.observedBy(ctx, row.Identity)
			case recordrelations.Messages, recordrelations.MessageParts:
				m, err = r.message(ctx, row.Identity[0])
			}
			if err != nil {
				return nil, err
			}
			known[key] = m
			if m != nil {
				out = append(out, m)
			}
		}
		if m != nil {
			m.text.WriteString(row.Text + "\n")
		}
	}
	return out, nil
}

// observedBy finds the message that delivered a recorded result. The lines of a
// file do not say which file it is, so the result's own path counts as shown.
func (r relationReader) observedBy(ctx context.Context, identity []string) (*shownMessage, error) {
	if len(identity) < 2 {
		return nil, nil
	}
	req := recordrelations.Request{Equal: map[string]any{"session_id": identity[0], "handle_id": identity[1]}}
	found, _, err := r.recorded(ctx, req, Scope{Sessions: identity[:1]})
	if err != nil || len(found) != 1 || found[0].messageID == "" {
		return nil, err
	}
	m, err := r.message(ctx, found[0].messageID)
	if m != nil && found[0].path != "" {
		m.text.WriteString(found[0].path + "\n")
	}
	return m, err
}

func (r relationReader) message(ctx context.Context, id string) (*shownMessage, error) {
	m := &shownMessage{messageID: id}
	err := r.db.QueryRowContext(ctx, `SELECT session_id FROM messages WHERE id = ?`, id).Scan(&m.sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

// keepVisible drops the locations in folders this caller does not see.
func (r relationReader) keepVisible(ctx context.Context, recorded *api.SourceContext) error {
	return r.work.use(ctx, func(facts *statementFacts) error {
		var failed error
		recorded.Locations = slices.DeleteFunc(recorded.Locations, func(at api.NavigationTarget) bool {
			visible, err := r.rootVisible(ctx, facts, at.ProjectID, at.RootID)
			failed = errors.Join(failed, err)
			return !visible
		})
		return failed
	})
}
