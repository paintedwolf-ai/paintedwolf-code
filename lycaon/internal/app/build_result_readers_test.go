package app

import (
	"context"
	"database/sql"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultrelations"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// A source the host forgot stops it from starting: a relation without one
// would read as empty.
func TestResultReadersNeedEverySource(t *testing.T) {
	store := testdbfixture.Open(t, "store.db")
	tasks := worker.NewSQLServices(store, 1).Tasks
	whole := resultrelations.Sources{
		Tasks: func(tx *sql.Tx) resultrelations.Tasks { return tasks.In(tx) },
		Workers: func(tx *sql.Tx) workerops.Reader {
			return workerops.NewReader(workerrecords.New(db.InSnapshot(tx)), tasks.In(tx), nil, nil)
		},
		Roots:     func(context.Context, *api.WorkerTask) []projectroot.RootRef { return nil },
		Promotion: promotionstate.New(),
		Preview: func(context.Context, *api.WorkerTask) (worker.PreviewFindings, bool) {
			return worker.PreviewFindings{}, false
		},
	}
	if _, err := resultReaderBinder(store, whole); err != nil {
		t.Fatalf("a host with every source does not start: %v", err)
	}
	sources := reflect.TypeFor[resultrelations.Sources]()
	for i := range sources.NumField() {
		// The binder takes its own snapshots.
		if sources.Field(i).Name == "Snapshot" {
			continue
		}
		src := whole
		reflect.ValueOf(&src).Elem().Field(i).SetZero()
		if _, err := resultReaderBinder(store, src); err == nil {
			t.Fatalf("the host starts without %s", sources.Field(i).Name)
		}
	}
}
