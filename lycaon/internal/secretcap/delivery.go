package secretcap

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

const (
	DeliveryPending       = "pending"
	DeliveryNotDispatched = "not_dispatched"
	DeliveryWithheld      = "withheld"
	DeliveryHandedOff     = "handed_off"
	DeliveryRedacted      = "redacted"

	// secretHistoryTimeout matches the SQLite store's 10-second busy_timeout so
	// concurrent workers queuing on the single SQLite writer connection do not
	// cancel before the busy handler completes.
	secretHistoryTimeout = 10 * time.Second
)

type deliveryState struct {
	outcome     string
	redacted    bool
	unconfirmed bool
}

// UseRecipient is one reviewed recipient as use history records it.
type UseRecipient struct {
	Label   string `json:"label"`
	Surface string `json:"surface"`
}

// Withhold records a policy refusal before handoff.
func (r *Resolution) Withhold(ctx context.Context) {
	if r != nil {
		r.recordIDs(ctx, DeliveryWithheld, r.selectedIDs(nil), "", false)
	}
}

// Redacted marks only identities consumed by the rewritten transport fields.
func (r *Resolution) Redacted(included func(string) bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.delivery == nil {
		r.delivery = map[string]deliveryState{}
	}
	for id := range r.selectedIDs(included) {
		state := r.delivery[id]
		state.redacted = true
		r.delivery[id] = state
	}
}

// HandOff records transport dispatch under the active release and unlock.
func (r *Resolution) HandOff(ctx context.Context, included func(string) bool) error {
	delivery, err := r.PrepareDelivery(ctx, included)
	if err != nil {
		return err
	}
	delivery.Commit(ctx)
	return nil
}

// ErrVaultLocked: a person-held value was about to leave while its chat was locked.
var ErrVaultLocked = errors.New("values a person holds are locked for this chat")

// HeldUnreleasedError names person-held values a consumer was about to
// receive without a reviewed release.
type HeldUnreleasedError struct{ Names []string }

func (e *HeldUnreleasedError) Error() string {
	return "a value a person holds has no reviewed release: " + strings.Join(e.Names, ", ")
}

// Finish settles attempts that never reached a consumer, including canceled calls.
func (r *Resolution) Finish(ctx context.Context) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.pendingLaunches > 0 {
		r.finishRequested = true
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	r.recordIDs(ctx, DeliveryNotDispatched, r.selectedIDs(nil), "", false)
}

func (r *Resolution) selectedIDs(included func(string) bool) map[string]bool {
	ids := map[string]bool{}
	if included == nil {
		for id := range r.values {
			ids[id] = true
		}
	} else {
		for _, b := range r.bindings {
			if included(b.path) {
				ids[b.id] = true
			}
		}
	}
	return ids
}

// recordIDs settles each selected use once; a handoff records its
// reviewed recipients and the unlock it used.
func (r *Resolution) recordIDs(ctx context.Context, delivery string, ids map[string]bool, unlockID string, localOnly bool) {
	if r == nil || r.service == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.delivery == nil {
		r.delivery = map[string]deliveryState{}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), secretHistoryTimeout)
	defer cancel()
	for id := range ids {
		state := r.delivery[id]
		if state.outcome != "" || state.unconfirmed && delivery != DeliveryHandedOff {
			continue
		}
		state.outcome = delivery
		if delivery == DeliveryHandedOff && state.redacted {
			state.outcome = DeliveryRedacted
		}
		r.delivery[id] = state
		v := r.values[id]
		if v.useID == "" {
			continue
		}
		params := db.UpdateManagedSecretDeliveryParams{Delivery: state.outcome, RecipientsJson: "[]", ID: v.useID}
		if state.outcome == DeliveryHandedOff {
			recipients, _ := r.releasedToLocked(v.fingerprint)
			if localOnly {
				recipients = slices.DeleteFunc(recipients, func(recipient secretmatch.Recipient) bool { return !recipient.IsLocal() })
			}
			params.RecipientsJson = useRecipientsJSON(recipients)
			if v.custody.Held() {
				params.UnlockID = sql.NullString{String: unlockID, Valid: unlockID != ""}
			}
		}
		if err := r.service.repository.queries.UpdateManagedSecretDelivery(ctx, params); err != nil {
			slog.WarnContext(ctx, "managed secret delivery history write failed", "secret_id", v.id, "tool_call_id", r.access.ToolCallID)
		}
	}
}

// decodeUseRecipients reads a stored recipient list; the column's CHECK
// admits only arrays, so a decode failure names no recipient.
func decodeUseRecipients(raw string) []UseRecipient {
	out := []UseRecipient{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return []UseRecipient{}
	}
	return out
}

func useRecipientsJSON(recipients []secretmatch.Recipient) string {
	out := make([]UseRecipient, 0, len(recipients))
	seen := map[UseRecipient]bool{}
	for _, recipient := range recipients {
		entry := UseRecipient{Label: recipient.Label, Surface: string(recipient.Surface)}
		if !seen[entry] {
			seen[entry] = true
			out = append(out, entry)
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}
