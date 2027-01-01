package recall

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/contentblob"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/search"
)

// RelationCaller is the invocation whose session records are read.
type RelationCaller struct {
	ProjectID string
	Topology  recordrelations.Topology
}

type relationReader struct {
	db      db.ReadHandle
	dataDir string
	caller  RelationCaller
	work    *statementWork
	router  *search.Router
}

// BindRelations attaches the transcript relations of one invocation.
func (s *Service) BindRelations(readers *recordrelations.Readers, caller RelationCaller) {
	if s == nil || s.db == nil || readers == nil || caller.Topology.SessionID == "" {
		return
	}
	r := relationReader{db: s.db, dataDir: s.dataDir, caller: caller, work: &statementWork{}, router: s.router}
	readers.Messages = r.messages
	readers.MessageParts = r.messageParts
	readers.Observations = r.observations
	readers.ObservationLines = r.observationLines
	readers.Search = r.search
}

// scope bounds a read of rel to the sessions the caller's topology owns, or to
// the projects a coordinator asked for.
func (r relationReader) scope(rel recordrelations.Name, req recordrelations.Request) Scope {
	asked, _ := req.Equal["scope"].(string)
	switch width, _ := r.caller.Topology.Width(rel, asked); width {
	case recordrelations.WidthAll:
		return Scope{}
	case recordrelations.WidthProject:
		if project := strings.TrimSpace(r.caller.ProjectID); project != "" {
			return Scope{ProjectID: project}
		}
		// A session in no project has nothing wider than itself.
		return Scope{Sessions: r.caller.Topology.OwnedSessions()}
	case recordrelations.WidthSession:
		return Scope{Sessions: []string{r.caller.Topology.SessionID}}
	default:
		return Scope{Sessions: r.caller.Topology.OwnedSessions()}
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

// storedBody returns a stored body. retained is false when the bytes were never
// stored, or are lost.
func (r relationReader) storedBody(projectID, sha string) (body []string, retained bool, err error) {
	if sha == "" {
		return nil, false, nil
	}
	raw, err := contentblob.Read(contentblob.StoreFor(r.dataDir, projectID), sha)
	if errors.Is(err, contentblob.ErrMissing) || errors.Is(err, contentblob.ErrDamaged) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, false, err
	}
	return body, true, nil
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

func optional[T ~string](value T) *T {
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
