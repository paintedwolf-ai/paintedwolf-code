package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/contentblob"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// RelationCaller is the invocation whose session records are read.
type RelationCaller struct {
	ProjectID string
	Topology  recordrelations.Topology
	// Stopping reports a held call that was asked to stop and still runs. May be nil.
	Stopping func(heldID string) bool
}

type relationReader struct {
	*Service
	caller RelationCaller
}

// BindRelations attaches the transcript relations of one invocation.
func (s *Service) BindRelations(readers *recordrelations.Readers, caller RelationCaller) {
	if s == nil || s.db == nil || readers == nil || caller.Topology.SessionID == "" {
		return
	}
	r := relationReader{Service: s, caller: caller}
	readers.Messages = r.messages
	readers.MessageParts = r.messageParts
	readers.Observations = recordrelations.CompleteReader(r.observations)
	readers.ObservationLines = r.observationLines
	readers.HeldCalls = r.heldCalls
}

func (s *Service) beginRead(ctx context.Context) (*sql.Tx, error) {
	if reader, ok := s.db.(db.ReadHandle); ok {
		return reader.BeginReadTx(ctx)
	}
	return s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}

// scope bounds a read to the sessions the caller's topology owns, or to the
// projects a coordinator asked for.
func (r relationReader) scope(widen string) Scope {
	switch top := r.caller.Topology; {
	case !top.IsWorker && widen == string(WidenAll):
		return Scope{}
	case !top.IsWorker && widen == string(WidenProject):
		return Scope{ProjectID: r.caller.ProjectID}
	default:
		sessions := []string{top.SessionID}
		if !top.IsWorker && widen != "session" {
			for _, id := range top.ChildWorkerSessions {
				if id != "" && !slices.Contains(sessions, id) {
					sessions = append(sessions, id)
				}
			}
			slices.Sort(sessions)
		}
		return Scope{Sessions: sessions}
	}
}

// ownWorker returns the worker a row names when the caller may see that worker.
func (r relationReader) ownWorker(id string) *string {
	top := r.caller.Topology
	if top.IsWorker {
		return optional(top.WorkerID)
	}
	if _, ok := top.ChildWorkerSessions[id]; !ok {
		return nil
	}
	return optional(id)
}

func (r relationReader) rootVisible(id string) bool {
	roots := r.caller.Topology.VisibleRoots
	return id == "" || roots == nil || roots[id]
}

// storedBody reads what a result said. resultAt is where that begins in the
// stored entries.
func (s *Service) storedBody(projectID, sha string, resultAt int64) ([]string, error) {
	raw, err := contentblob.Read(contentblob.StoreFor(s.dataDir, projectID), sha)
	if err != nil {
		return nil, err
	}
	var body []string
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	return body[min(max(resultAt, 0), int64(len(body))):], nil
}

// recordedLines returns the physical lines of a stored body. retained is false
// when the bytes were never stored, or are lost.
func (s *Service) recordedLines(projectID, sha string, resultAt int64) (lines []string, retained bool, err error) {
	if sha == "" {
		return nil, false, nil
	}
	body, err := s.storedBody(projectID, sha, resultAt)
	if errors.Is(err, contentblob.ErrMissing) || errors.Is(err, contentblob.ErrDamaged) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return physicalLines(body), true, nil
}

// physicalLines numbers a body by its line breaks. One body entry may hold a
// whole tool result.
func physicalLines(body []string) []string {
	text := strings.TrimSuffix(strings.Join(body, "\n"), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// equalText adds the text equalities of a request that name a stored column.
func equalText(req recordrelations.Request, columns map[string]string) (where []string, args []any) {
	for _, name := range slices.Sorted(maps.Keys(columns)) {
		if v, ok := req.Equal[name].(string); ok {
			where = append(where, columns[name]+" = ?")
			args = append(args, v)
		}
	}
	return where, args
}

func optional(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func flag(value bool) int64 {
	if value {
		return 1
	}
	return 0
}
