package projectsource

import (
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// sourcePlanKind names one source mutation plan. Plans persist in the
// mutation journal and history, so an undeclared kind is refused on decode.
type sourcePlanKind string

const (
	sourcePlanWrite      = sourcePlanKind(db.SourceMutationKindWrite)
	sourcePlanBatchWrite = sourcePlanKind(db.SourceMutationKindBatchWrite)
	sourcePlanCreate     = sourcePlanKind(db.SourceMutationKindCreate)
	sourcePlanCopy       = sourcePlanKind(db.SourceMutationKindCopy)
	sourcePlanRename     = sourcePlanKind(db.SourceMutationKindRename)
	sourcePlanDelete     = sourcePlanKind(db.SourceMutationKindDelete)
	sourcePlanRestore    = sourcePlanKind(db.SourceMutationKindRestore)
	sourcePlanMode       = sourcePlanKind(db.SourceMutationKindMode)
)

// sourcePlanTraits declares what a plan kind records.
type sourcePlanTraits struct {
	// op is the source change the plan records; a batch records one per write.
	op api.SourceChangeOp
	// lifecycle plans create, move or remove an entry, so its file or folder
	// kind travels with the change.
	lifecycle bool
	// history plans get an undoable source history entry when they change.
	history bool
	// recovery plans bind native trash recovery when one is held.
	recovery bool
}

var sourcePlanKinds = map[db.SourceMutationKind]sourcePlanTraits{
	db.SourceMutationKindWrite:      {op: api.SourceChangeOpWrite},
	db.SourceMutationKindBatchWrite: {},
	db.SourceMutationKindCreate:     {op: api.SourceChangeOpCreate, lifecycle: true, history: true},
	db.SourceMutationKindCopy:       {op: api.SourceChangeOpCreate, lifecycle: true, history: true},
	db.SourceMutationKindRename:     {op: api.SourceChangeOpRename, lifecycle: true, history: true},
	db.SourceMutationKindDelete:     {op: api.SourceChangeOpDelete, lifecycle: true, history: true, recovery: true},
	db.SourceMutationKindRestore:    {op: api.SourceChangeOpCreate, lifecycle: true, recovery: true},
	db.SourceMutationKindMode:       {op: api.SourceChangeOpWrite, history: true},
}

func (k sourcePlanKind) traits() sourcePlanTraits { return sourcePlanKinds[db.SourceMutationKind(k)] }

// UnmarshalJSON refuses a plan kind nothing declares. The empty kind is a
// plan's zero value, which durable rows hold before planning; it has no traits.
func (k *sourcePlanKind) UnmarshalJSON(raw []byte) error {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	if _, ok := sourcePlanKinds[db.SourceMutationKind(s)]; !ok && s != "" {
		return fmt.Errorf("unknown source mutation plan kind %q", s)
	}
	*k = sourcePlanKind(s)
	return nil
}
