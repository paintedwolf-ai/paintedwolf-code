package cadence

import (
	"testing"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAClaimKeptAliveAsItIsRecoveredStaysHeld(t *testing.T) {
	clock := newTestClock()
	database := testdbfixture.Open(t, "cadence.db")
	cadence, store := newTestCadenceOn(t, clock, database)
	dir := t.TempDir()
	testutil.FailErr(t, "record the baseline", cadence.BaselineRoot(t.Context(), dir))
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "resolve the project", err)
	rows, err := store.Series.ListSeriesForPath(t.Context(), canonical)
	testutil.FailErr(t, "list the scanners", err)
	held := rows[0]
	held.DispatchToken = "held"
	held.ClaimHeartbeatAt = clock.Now().Add(-scanbase.DispatchClaimTTL)
	testutil.FailErr(t, "store the claim", scantest.SetSeries(t.Context(), store.Series, held))

	cadence.series = scanbase.NewSQLStore(testdbfixture.BeforeWrite(database, func() {
		testutil.FailErr(t, "keep the claim alive", store.Series.HeartbeatClaim(t.Context(), held, clock.Now()))
	})).Series
	_, err = (claimBook{c: cadence}).claimDueSeries(t.Context(), canonical)
	testutil.FailErr(t, "claim due scanners", err)

	got, err := store.Series.GetSeries(t.Context(), canonical, held.ScannerID)
	testutil.FailErr(t, "read the claim", err)
	if got.DispatchToken != held.DispatchToken || !got.ClaimHeartbeatAt.Equal(clock.Now()) {
		t.Fatalf("claim = %q with heartbeat %s, want %q with heartbeat %s", got.DispatchToken, got.ClaimHeartbeatAt, held.DispatchToken, clock.Now())
	}
}
