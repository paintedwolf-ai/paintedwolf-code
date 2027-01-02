package api_test

import (
	"context"
	"database/sql"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/db"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/usernotice"
)

// refusingRounds fails a backup while it saves the unfinished worker rounds, the
// step that needs a sandbox.
type refusingRounds struct {
	db.ReadHandle
	backingUp atomic.Bool
	hits      atomic.Int32
	err       error
}

func (d *refusingRounds) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if !d.backingUp.Load() {
		return d.ReadHandle.QueryContext(ctx, query, args...)
	}
	d.hits.Add(1)
	return nil, d.err
}

func backupRefusalCase(t *testing.T, notices *usernotice.Catalog, cause error) confinementOperationCase {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "store.db")
	store := testdbfixture.OpenPath(t, path)
	database := &refusingRounds{ReadHandle: store, err: cause}
	srv := contractfixture.NewTestServer(t, contractfixture.WithSessionStore(sessionstore.NewSQL(store)), func(d *hostapi.Dependencies) {
		d.Core.UserNotices = notices
		d.Core.Database = database
		d.Storage.DataDir, d.Storage.StorePath = dir, path
	})
	contractfixture.StopBackgroundOnCleanup(t, srv)
	return confinementOperationCase{
		srv: srv, hits: &database.hits,
		build: func(_ *testing.T, op specConfinementOperation) *http.Request {
			database.backingUp.Store(true)
			return contractfixture.NewAuthedRequest(op.Method, op.Path, nil)
		},
	}
}
