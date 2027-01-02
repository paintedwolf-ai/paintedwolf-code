package shell

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A connection that cannot get its column limit back is reported.
func TestALimitThatStaysChangedIsAnError(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "wide.db"))
	testutil.FailErr(t, "open", err)
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(t.Context())
	testutil.FailErr(t, "connect", err)
	if err := wide([]*sql.Conn{conn}, conn.Close); err == nil {
		t.Error("the connection closed with its limit changed, and no error says so")
	}
}
