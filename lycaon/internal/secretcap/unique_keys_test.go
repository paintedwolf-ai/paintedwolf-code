package secretcap

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A second insert holding any unique key of a stored record is refused with
// that key's typed conflict before the insert runs.
func TestDuplicateUniqueKeyReturnsTypedConflict(t *testing.T) {
	service, _, _ := testService(t)
	owner := testOwner(t, service)
	now := service.repository.now().UTC()
	detected := func(scope, variable, operation string) PutRequest {
		req := PutRequest{
			ProjectID: testdbseed.DefaultProjectID, SessionID: "root-1", OperationID: operation,
			Name: "Key", Purpose: "unique key test", Scope: scope, Origin: OriginDetected,
			Variable: variable, Value: "unique-key-value-123456",
		}
		if scope == ScopeChat {
			req.ChatSessionID = "root-1"
		}
		return req
	}
	settings := func(variable, operation string) PutRequest {
		return PutRequest{
			ProjectID: testdbseed.DefaultProjectID, PersonID: owner, OperationID: operation,
			Name: "Key", Purpose: "unique key test", Scope: ScopeProject, Origin: OriginSettingsEntered,
			Variable: variable, Value: "unique-key-value-123456",
		}
	}
	cases := []struct {
		name          string
		stored, again PutRequest
		want          error
	}{
		{"project variable", detected(ScopeProject, "PROJECT_KEY", "op-a"), detected(ScopeProject, "PROJECT_KEY", "op-b"), errVariableHeld},
		{"chat variable", detected(ScopeChat, "CHAT_KEY", "op-c"), detected(ScopeChat, "CHAT_KEY", "op-d"), errVariableHeld},
		{"session operation", detected(ScopeChat, "SESSION_OP_A", "op-e"), detected(ScopeChat, "SESSION_OP_B", "op-e"), errOperationHeld},
		{"sessionless operation", settings("SESSIONLESS_A", "op-f"), settings("SESSIONLESS_B", "op-f"), errOperationHeld},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testutil.FailErr(t, "store first record",
				service.repository.createWithFirstVersion(t.Context(), uuid.NewString(), tc.stored, now, nil))
			err := service.repository.createWithFirstVersion(t.Context(), uuid.NewString(), tc.again, now, nil)
			if !errors.Is(err, tc.want) || db.IsUniqueConstraint(err) {
				t.Fatalf("duplicate insert: %v, want %v before the insert", err, tc.want)
			}
		})
	}

	t.Run("index backstop", func(t *testing.T) {
		id := uuid.NewString()
		testutil.FailErr(t, "store first record",
			service.repository.createWithFirstVersion(t.Context(), id, detected(ScopeChat, "BACKSTOP_A", "op-g"), now, nil))
		err := service.repository.createWithFirstVersion(t.Context(), id, detected(ScopeChat, "BACKSTOP_B", "op-h"), now, nil)
		if !errors.Is(err, db.ErrUniqueConflict) || !db.IsUniqueConstraint(err) {
			t.Fatalf("duplicate primary key: %v, want db.ErrUniqueConflict", err)
		}
	})
}
