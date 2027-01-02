package store

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSessionUntrustedContentOmitsClaimOnReadError(t *testing.T) {
	t.Parallel()
	sqlDB := testdbfixture.Open(t, "untrusted_omit_on_error.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(sqlDB)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)

	// Close the underlying DB before warming the cache so the untrusted query fails.
	testutil.FailErr(t, "Close", sqlDB.Close())

	if st.Evidence.SessionUntrustedContent(sess.ID) {
		t.Fatal("SessionUntrustedContent returned true on read error; want false so event stream does not stamp an unverified untrusted mark")
	}
}
