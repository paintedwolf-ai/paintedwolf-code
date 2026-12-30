package settings_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAskQuietDayExpiresAndChatSurvives(t *testing.T) {
	t.Parallel()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStore", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())

	day, created := gate.PutAskQuiet(hitl.AskQuiet{
		ChatSessionID: "chat-1",
		Key:           "authority_misuse:aws-cli/s3-remove-bucket",
		Label:         "aws-cli / s3-remove-bucket",
	}, hitl.DayRungTTLSeconds)
	if !created || day.ID == "" || day.ExpiresAt == nil {
		t.Fatalf("day quiet = %+v created=%v", day, created)
	}
	if ttl := time.Until(*day.ExpiresAt); ttl < 24*time.Hour-5*time.Second || ttl > 24*time.Hour+5*time.Second {
		t.Fatalf("day quiet TTL = %v, want ~24h", ttl)
	}
	if _, ok := gate.AskQuietLive("chat-1", day.Key); !ok {
		t.Fatal("day quiet should be live")
	}

	timed, created := gate.PutAskQuiet(hitl.AskQuiet{
		ChatSessionID: "chat-1",
		Key:           "authority_misuse:short-ttl/check",
		Label:         "short-ttl / check",
	}, 1)
	if !created || timed.ID == "" || timed.ExpiresAt == nil {
		t.Fatalf("timed quiet = %+v created=%v", timed, created)
	}
	if _, ok := gate.AskQuietLive("chat-1", timed.Key); !ok {
		t.Fatal("timed quiet should be live before expiry")
	}

	chat, created := gate.PutAskQuiet(hitl.AskQuiet{
		ChatSessionID: "chat-1",
		Key:           "secret_outbound:aws-access-token\x00seam:fetch\x00host:api.example.com",
		Label:         "aws-access-token → api.example.com",
	}, 0)
	if !created || chat.ExpiresAt != nil {
		t.Fatalf("chat quiet = %+v created=%v", chat, created)
	}

	gate.NoteAskQuietSuppressed("chat-1", chat.Key)
	listed := gate.ListAskQuiets("chat-1")
	if len(listed) != 3 {
		t.Fatalf("list = %d, want 3", len(listed))
	}
	var suppressed int
	for _, q := range listed {
		if q.ID == chat.ID {
			suppressed = q.Suppressed
		}
	}
	if suppressed != 1 {
		t.Fatalf("suppressed = %d", suppressed)
	}

	// Let the timed quiet expire naturally without manual revocation; day and chat quiets survive.
	if wait := time.Until(*timed.ExpiresAt) + 25*time.Millisecond; wait > 0 {
		time.Sleep(wait)
	}
	if _, ok := gate.AskQuietLive("chat-1", timed.Key); ok {
		t.Fatal("expired quiet must no longer be live")
	}
	for _, q := range gate.ListAskQuiets("chat-1") {
		if q.ID == timed.ID {
			t.Fatalf("expired quiet still listed: %+v", q)
		}
	}
	if _, ok := gate.AskQuietLive("chat-1", day.Key); !ok {
		t.Fatal("day quiet should remain live after shorter quiet expires")
	}
	if _, ok := gate.AskQuietLive("chat-1", chat.Key); !ok {
		t.Fatal("chat quiet should survive timed quiet expiry")
	}
	reissued, created := gate.PutAskQuiet(hitl.AskQuiet{
		ChatSessionID: "chat-1",
		Key:           timed.Key,
		Label:         "reissued after expiry",
	}, hitl.DayRungTTLSeconds)
	if !created || reissued.ExpiresAt == nil || !reissued.ExpiresAt.After(time.Now()) {
		t.Fatalf("reissue after natural expiry = %+v created=%v", reissued, created)
	}

	if !gate.RevokeAskQuiet(day.ID) {
		t.Fatal("revoke day")
	}
	if _, ok := gate.AskQuietLive("chat-1", day.Key); ok {
		t.Fatal("revoked day should be gone")
	}
	if _, ok := gate.AskQuietLive("chat-1", chat.Key); !ok {
		t.Fatal("chat quiet should remain")
	}

	gate.ForgetSession("chat-1")
	if len(gate.ListAskQuiets("chat-1")) != 0 {
		t.Fatal("ForgetSession must clear quiets")
	}
}

func TestAskQuietActiveDuplicatePreservesOwnerAndExpiry(t *testing.T) {
	t.Parallel()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStore", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	first, _ := gate.PutAskQuiet(hitl.AskQuiet{
		ChatSessionID: "chat", Key: "authority_misuse:pack/rule", Label: "first", OwnerOperationID: "operation-1",
	}, 60)
	second, created := gate.PutAskQuiet(hitl.AskQuiet{
		ChatSessionID: "chat", Key: "authority_misuse:pack/rule", Label: "second", OwnerOperationID: "operation-2",
	}, 60)
	if created {
		t.Fatal("active duplicate should not report created")
	}
	if first.ID != second.ID {
		t.Fatalf("id drift %q vs %q", first.ID, second.ID)
	}
	if second.Label != "first" || second.OwnerOperationID != "operation-1" {
		t.Fatalf("active authority was overwritten: %+v", second)
	}
	if first.ExpiresAt == nil || second.ExpiresAt == nil || !first.ExpiresAt.Equal(*second.ExpiresAt) {
		t.Fatalf("active expiry changed: first=%+v second=%+v", first, second)
	}
	if gate.RevokeAskQuietInstalledBy(first.ID, "operation-2") {
		t.Fatal("foreign operation revoked quiet")
	}
	if _, ok := gate.AskQuietLive("chat", first.Key); !ok {
		t.Fatal("foreign rollback removed live quiet")
	}
	if !gate.RevokeAskQuietInstalledBy(first.ID, "operation-1") {
		t.Fatal("installing operation could not revoke quiet")
	}
	reissued, created := gate.PutAskQuiet(hitl.AskQuiet{
		ChatSessionID: "chat", Key: first.Key, Label: "reissued", OwnerOperationID: "operation-2",
	}, 60)
	if !created || reissued.OwnerOperationID != "operation-2" || reissued.ExpiresAt == nil || !reissued.ExpiresAt.After(time.Now()) {
		t.Fatalf("reissue = %+v created=%v", reissued, created)
	}
}
