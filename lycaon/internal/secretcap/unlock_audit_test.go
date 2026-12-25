package secretcap

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/presence"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// An unlock's row records when it ended and why; a row a stopped engine
// left open closes as restart at the next boot.
func TestUnlockAuditRecordsHowEachUnlockEnded(t *testing.T) {
	service, _, _ := testService(t)
	owner := testOwner(t, service)
	at := time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)
	record := func(id string) presence.Unlock {
		unlock := presence.NewUnlock("root-1", presence.Verified{
			ChallengeID: id, PersonID: owner, Authenticator: string(api.PresenceAuthenticatorMacOS), WindowLabel: "main", VerifiedAt: at,
		})
		tx, err := service.repository.handle.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin", err)
		testutil.FailErr(t, "record unlock", RecordUnlock(t.Context(), tx, testdbseed.DefaultProjectID, unlock))
		testutil.FailErr(t, "commit", tx.Commit())
		return unlock
	}
	ended := record("11111111-1111-4111-8111-111111111111")
	record("22222222-2222-4222-8222-222222222222")
	away := record("33333333-3333-4333-8333-333333333333")

	service.Reveals.RecordUnlockEnd(t.Context(), ended, presence.EndScreenLocked, at.Add(time.Minute))
	service.Reveals.RecordUnlockEnd(t.Context(), away, presence.EndAway, at.Add(time.Minute))
	// The first end stands.
	service.Reveals.RecordUnlockEnd(t.Context(), ended, presence.EndIdle, at.Add(time.Hour))
	testutil.FailErr(t, "close left open", service.Reveals.CloseUnlocksLeftOpen(t.Context()))

	reasons := map[string]string{}
	rows, err := service.repository.handle.QueryContext(t.Context(), `SELECT id, end_reason FROM vault_unlocks`)
	testutil.FailErr(t, "read unlocks", err)
	defer rows.Close()
	for rows.Next() {
		var id, reason string
		testutil.FailErr(t, "scan unlock", rows.Scan(&id, &reason))
		reasons[id] = reason
	}
	testutil.FailErr(t, "iterate unlocks", rows.Err())
	if reasons["11111111-1111-4111-8111-111111111111"] != string(presence.EndScreenLocked) ||
		reasons["22222222-2222-4222-8222-222222222222"] != string(presence.EndRestart) ||
		reasons["33333333-3333-4333-8333-333333333333"] != string(presence.EndAway) {
		t.Fatalf("end reasons = %v", reasons)
	}
}

func TestUnlockAuditRecordsLinuxAuthenticators(t *testing.T) {
	service, _, _ := testService(t)
	owner := testOwner(t, service)
	at := time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)
	const id = "33333333-3333-4333-8333-333333333333"
	unlock := presence.NewUnlock("root-1", presence.Verified{
		ChallengeID: id, PersonID: owner, Authenticator: string(api.PresenceAuthenticatorLinux), WindowLabel: "main", VerifiedAt: at,
	})
	tx, err := service.repository.handle.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	testutil.FailErr(t, "record "+string(api.PresenceAuthenticatorLinux)+" unlock", RecordUnlock(t.Context(), tx, testdbseed.DefaultProjectID, unlock))
	testutil.FailErr(t, "commit", tx.Commit())
	var recorded string
	testutil.FailErr(t, "read unlock audit", service.repository.handle.QueryRowContext(t.Context(),
		`SELECT authenticator FROM vault_unlocks WHERE id = ?`, id).Scan(&recorded))
	if recorded != string(api.PresenceAuthenticatorLinux) {
		t.Fatalf("unlock authenticator = %q, want %q", recorded, string(api.PresenceAuthenticatorLinux))
	}
}
