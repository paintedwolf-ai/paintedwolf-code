package app

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/resultrelations"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// wireResultReaders connects the relations over workers' results and
// workspaces to the services that answer for them.
func (b *serveBuilder) wireResultReaders() error {
	bind, err := resultReaderBinder(b.storage.Database, resultSources(b.workerRuntime, b.storage.Projects, b.sessions.Manager.Promotion))
	if err != nil {
		return err
	}
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(bind)
	return nil
}

func resultSources(workers *workerruntime.Runtime, projects *project.SQLRegistry, promotion resultrelations.Promotion) resultrelations.Sources {
	return resultrelations.Sources{
		Tasks: func(tx *sql.Tx) resultrelations.Tasks { return workers.Tasks.In(tx) },
		// Only what a worker admits is read here, and neither a pending decision
		// nor an approval changes that; the plan reads other landings itself.
		Workers: func(tx *sql.Tx) workerops.Reader {
			return workerops.NewReader(workerrecords.New(db.InSnapshot(tx)), workers.Tasks.In(tx), nil, nil, nil)
		},
		Lineage: workers.Queue.Branches.LineageTx,
		Roots: func(ctx context.Context, tx *sql.Tx, task *api.WorkerTask) []projectroot.RootRef {
			return worker.TaskRootRefs(ctx, task, projects.In(tx))
		},
		Promotion: promotion,
	}
}

type readTxDB interface {
	BeginReadTx(ctx context.Context) (*sql.Tx, error)
}

// resultReaderBinder binds the result relations for each invocation over
// snapshots of database.
func resultReaderBinder(database readTxDB, src resultrelations.Sources) (func(context.Context, tools.ToolContext, *recordrelations.Readers), error) {
	src.Snapshot = func(ctx context.Context) (*sql.Tx, func(), error) {
		tx, err := database.BeginReadTx(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("take a snapshot of the records: %w", err)
		}
		return tx, func() { _ = tx.Rollback() }, nil
	}
	if err := src.Check(); err != nil {
		return nil, err
	}
	return func(_ context.Context, tctx tools.ToolContext, readers *recordrelations.Readers) {
		if readers != nil {
			resultrelations.Bind(readers, src, recordaccess.Topology(tctx))
		}
	}, nil
}
